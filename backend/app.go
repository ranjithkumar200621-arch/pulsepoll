package backend

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/crypto/bcrypt"
)

const (
	updates         = "pulsepoll:updates"
	voteLimit       = 10000
	sessionLifetime = 7 * 24 * time.Hour
)

type poll struct {
	ID       string    `bson:"_id" json:"id"`
	Owner    string    `json:"-"`
	Question string    `json:"question"`
	Options  []string  `json:"options"`
	Counts   []int     `json:"counts"`
	Closed   bool      `json:"closed"`
	Total    int       `json:"total"`
	Version  int       `json:"version"`
	Created  time.Time `json:"created"`
}

type app struct {
	polls, users, sessions *mongo.Collection
	redis                  *redis.Client
	secure                 bool
	mu                     sync.Mutex
	viewers                map[string]map[chan poll]struct{}
	streamSlots            chan struct{}
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func token() string {
	var bytes [24]byte
	rand.Read(bytes[:])
	return hex.EncodeToString(bytes[:])
}

func fingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func validToken(value string) bool {
	if len(value) != 48 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func fail(c *gin.Context, status int, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}

func (a *app) cookie(c *gin.Context, name, value string, age time.Duration) {
	if a.secure {
		name = "__Host-" + name
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name: name, Value: value, Path: "/", HttpOnly: true, Secure: a.secure,
		SameSite: http.SameSiteLaxMode, MaxAge: int(age.Seconds()),
	})
}

func (a *app) readCookie(c *gin.Context, name string) string {
	if a.secure {
		name = "__Host-" + name
	}
	value, _ := c.Cookie(name)
	if !validToken(value) {
		return ""
	}
	return value
}

func (a *app) viewer(c *gin.Context) string {
	if value := a.readCookie(c, "viewer"); value != "" {
		return value
	}
	value := token()
	a.cookie(c, "viewer", value, 365*24*time.Hour)
	return value
}

type accountRecord struct {
	Email     string    `bson:"_id" json:"email"`
	Username  string    `json:"username"`
	Created   time.Time `json:"created"`
	Principal string    `json:"-"`
	Hash      string    `json:"-"`
	Deleting  bool      `json:"-"`
}

var usernamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{2,23}$`)

func (u accountRecord) ownerID() string {
	if u.Principal != "" {
		return u.Principal
	}
	return u.Email
}

func (a *app) currentAccount(c *gin.Context) (accountRecord, error) {
	var user accountRecord
	value := a.readCookie(c, "session")
	if value == "" {
		return user, nil
	}
	ctx := c.Request.Context()
	var session struct{ Owner, Principal string }
	err := a.sessions.FindOne(ctx, bson.M{
		"_id": fingerprint(value), "expires": bson.M{"$gt": time.Now()},
	}).Decode(&session)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return user, nil
	}
	if err != nil {
		return user, err
	}
	err = a.users.FindOne(ctx, bson.M{"_id": session.Owner}).Decode(&user)
	if errors.Is(err, mongo.ErrNoDocuments) || (err == nil && user.Principal != session.Principal) {
		return accountRecord{}, nil
	}
	return user, err
}

func (a *app) owner(c *gin.Context) (string, error) {
	user, err := a.currentAccount(c)
	if user.Deleting {
		return "", err
	}
	return user.ownerID(), err
}

func (a *app) requireOwner(c *gin.Context) (string, bool) {
	owner, err := a.owner(c)
	if err != nil {
		fail(c, 503, "Account service unavailable.")
	} else if owner == "" {
		fail(c, 401, "Sign in to manage polls.")
	}
	return owner, err == nil && owner != ""
}

func parse(c *gin.Context, value any) bool {
	if err := c.ShouldBindJSON(value); err != nil {
		fail(c, 400, "Invalid request.")
		return false
	}
	return true
}

func (a *app) allowAccountAttempt(c *gin.Context, email string) bool {
	ctx := c.Request.Context()
	// Expiring counters are shared by all replicas.
	limit := redis.NewScript(`
local ip = redis.call('INCR', KEYS[2])
if ip == 1 then redis.call('EXPIRE', KEYS[2], 60) end
if ip > 120 then return 1 end
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('EXPIRE', KEYS[1], 60) end
if n > 12 then return 1 end
return 0
`)
	blocked, err := limit.Run(ctx, a.redis, []string{
		"pulsepoll:auth:" + fingerprint(email),
		"pulsepoll:auth-peer:" + fingerprint(c.ClientIP()),
	}).Int()
	if err != nil {
		fail(c, 503, "Account service unavailable.")
		return false
	}
	if blocked != 0 {
		fail(c, 429, "Too many attempts. Try again in a minute.")
		return false
	}

	return true
}

func (a *app) account(c *gin.Context) {
	var input struct{ Email, Password, Username string }
	if !parse(c, &input) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(input.Email))
	if len(email) > 254 || strings.Count(email, "@") != 1 ||
		strings.HasPrefix(email, "@") || strings.HasSuffix(email, "@") ||
		strings.ContainsAny(email, " \t\r\n") || len(input.Password) < 8 || len(input.Password) > 72 {
		fail(c, 400, "Enter an email and a password of 8–72 bytes.")
		return
	}
	ctx := c.Request.Context()
	if !a.allowAccountAttempt(c, email) {
		return
	}
	var err error

	var principal string
	if c.FullPath() == "/api/signup" {
		username := strings.ToLower(strings.TrimSpace(input.Username))
		if !usernamePattern.MatchString(username) {
			fail(c, 400, "Use 3–24 letters, numbers, or underscores, starting with a letter.")
			return
		}
		principal = token()
		hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
		if err != nil {
			fail(c, 500, "Could not create your account.")
			return
		}
		_, err = a.users.InsertOne(ctx, accountRecord{Email: email, Username: username, Hash: string(hash), Principal: principal, Created: time.Now().UTC()})
		if mongo.IsDuplicateKeyError(err) {
			fail(c, 409, "That email or username is already in use.")
			return
		}
		if err != nil {
			fail(c, 503, "Account service unavailable.")
			return
		}
	} else {
		var user accountRecord
		err := a.users.FindOne(ctx, bson.M{"_id": email}).Decode(&user)
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			fail(c, 503, "Account service unavailable.")
			return
		}
		if err != nil || user.Deleting || bcrypt.CompareHashAndPassword([]byte(user.Hash), []byte(input.Password)) != nil {
			fail(c, 401, "Email or password is incorrect.")
			return
		}
		principal = user.Principal
	}
	session := token()
	_, err = a.sessions.InsertOne(ctx, bson.M{
		"_id": fingerprint(session), "owner": email, "principal": principal, "expires": time.Now().Add(sessionLifetime),
	})
	if err != nil {
		fail(c, 503, "Could not start your session. Try signing in.")
		return
	}
	a.cookie(c, "session", session, sessionLifetime)
	c.JSON(200, gin.H{"email": email})
}

func (a *app) logout(c *gin.Context) {
	if value := a.readCookie(c, "session"); value != "" {
		if _, err := a.sessions.DeleteOne(c.Request.Context(), bson.M{"_id": fingerprint(value)}); err != nil {
			fail(c, 503, "Could not sign out. Try again.")
			return
		}
	}
	a.cookie(c, "session", "", -time.Second)
	c.Status(204)
}

func (a *app) profile(c *gin.Context) {
	user, err := a.currentAccount(c)
	if err != nil {
		fail(c, 503, "Account service unavailable.")
		return
	}
	if user.Email == "" {
		fail(c, 401, "Sign in to view your profile.")
		return
	}
	c.JSON(200, gin.H{"email": user.Email, "username": user.Username,
		"created": user.Created, "deleting": user.Deleting})
}

func (a *app) deleteAccount(c *gin.Context) {
	var input struct{ Reason, Password string }
	if !parse(c, &input) {
		return
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" || utf8.RuneCountInString(reason) > 500 || len(input.Password) == 0 || len(input.Password) > 72 {
		fail(c, 400, "Enter your password and a reason of 1–500 characters.")
		return
	}
	user, err := a.currentAccount(c)
	if err != nil {
		fail(c, 503, "Account service unavailable.")
		return
	}
	if user.Email == "" {
		fail(c, 401, "Sign in to delete your account.")
		return
	}
	if !a.allowAccountAttempt(c, user.Email) {
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(user.Hash), []byte(input.Password)) != nil {
		fail(c, 403, "Password is incorrect.")
		return
	}
	ctx := c.Request.Context()
	filter := bson.M{"_id": user.Email, "hash": user.Hash}
	// Block new authenticated operations before cleanup. The current session can retry cleanup.
	result, err := a.users.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"deleting": true}})
	if err == nil && result.MatchedCount > 0 {
		_, err = a.polls.DeleteMany(ctx, bson.M{"owner": user.ownerID()})
		if err == nil {
			_, err = a.users.DeleteOne(ctx, filter)
		}
	}
	if err != nil {
		fail(c, 503, "Deletion could not finish. Retry from your profile.")
		return
	}
	// Account lookup revokes sessions immediately, even if removing the records fails.
	sessionFilter := bson.M{"owner": user.Email, "principal": user.Principal}
	if user.Principal == "" {
		sessionFilter["principal"] = bson.M{"$in": bson.A{"", nil}}
	}
	if _, err := a.sessions.DeleteMany(ctx, sessionFilter); err != nil {
		log.Printf("remove revoked sessions: %v", err)
	}
	a.cookie(c, "session", "", -time.Second)
	c.Status(204)
}

func (a *app) deletePoll(c *gin.Context) {
	owner, ok := a.requireOwner(c)
	if !ok {
		return
	}
	var p poll
	err := a.polls.FindOneAndDelete(c.Request.Context(), bson.M{"_id": c.Param("id"), "owner": owner},
		options.FindOneAndDelete().SetProjection(bson.M{"voters": 0})).Decode(&p)
	if err != nil {
		pollError(c, err)
		return
	}
	a.publish(poll{ID: p.ID, Version: p.Version + 1})
	c.Status(204)
}

func cleanPoll(question string, choices []string) (string, bool) {
	question = strings.TrimSpace(question)
	if question == "" || utf8.RuneCountInString(question) > 160 || len(choices) < 2 || len(choices) > 8 {
		return "", false
	}
	seen := make(map[string]bool, len(choices))
	for i, choice := range choices {
		choice = strings.TrimSpace(choice)
		key := strings.ToLower(choice)
		if choice == "" || utf8.RuneCountInString(choice) > 80 || seen[key] {
			return "", false
		}
		seen[key] = true
		choices[i] = choice
	}
	return question, true
}

func (a *app) create(c *gin.Context) {
	owner, ok := a.requireOwner(c)
	if !ok {
		return
	}
	var input struct {
		Question string
		Options  []string
	}
	if !parse(c, &input) {
		return
	}
	question, ok := cleanPoll(input.Question, input.Options)
	if !ok {
		fail(c, 400, "Enter a question and 2–8 distinct options.")
		return
	}
	p := poll{ID: token(), Owner: owner, Question: question, Options: input.Options,
		Counts: make([]int, len(input.Options)), Created: time.Now().UTC()}
	if _, err := a.polls.InsertOne(c.Request.Context(), p); err != nil {
		fail(c, 503, "Could not create poll.")
		return
	}
	// A creation already in flight can insert after account deletion starts.
	currentOwner, err := a.owner(c)
	if err != nil || currentOwner != owner {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := a.polls.DeleteOne(ctx, bson.M{"_id": p.ID, "owner": owner}); err != nil {
			log.Printf("clean up unowned poll: %v", err)
		}
		fail(c, 503, "Could not create poll.")
		return
	}
	c.JSON(201, p)
}

func (a *app) list(c *gin.Context) {
	owner, ok := a.requireOwner(c)
	if !ok {
		return
	}
	filter := bson.M{"owner": owner}
	if before := c.Query("before"); before != "" {
		stamp, id, _ := strings.Cut(before, "/")
		date, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || !validToken(id) {
			fail(c, 400, "Invalid page.")
			return
		}
		filter["$or"] = bson.A{
			bson.M{"created": bson.M{"$lt": date}},
			bson.M{"created": date, "_id": bson.M{"$lt": id}},
		}
	}
	ctx := c.Request.Context()
	cursor, err := a.polls.Find(ctx, filter, options.Find().SetLimit(51).
		SetSort(bson.D{{Key: "created", Value: -1}, {Key: "_id", Value: -1}}).SetProjection(bson.M{"voters": 0}))
	if err != nil {
		fail(c, 503, "Could not load polls.")
		return
	}
	result := []poll{}
	if err := cursor.All(ctx, &result); err != nil {
		fail(c, 503, "Could not load polls.")
		return
	}
	next := ""
	if len(result) > 50 {
		result = result[:50]
		next = result[49].Created.Format(time.RFC3339Nano) + "/" + result[49].ID
	}
	c.JSON(200, gin.H{"polls": result, "next": next})
}

func (a *app) load(ctx context.Context, id string) (poll, error) {
	var p poll
	err := a.polls.FindOne(ctx, bson.M{"_id": id},
		options.FindOne().SetProjection(bson.M{"voters": 0})).Decode(&p)
	return p, err
}

func pollError(c *gin.Context, err error) {
	if errors.Is(err, mongo.ErrNoDocuments) {
		fail(c, 404, "Poll not found.")
		return
	}
	fail(c, 503, "Poll service unavailable.")
}

func (a *app) get(c *gin.Context) {
	ctx := c.Request.Context()
	p, err := a.load(ctx, c.Param("id"))
	if err != nil {
		pollError(c, err)
		return
	}
	voter := fingerprint(a.viewer(c))
	count, err := a.polls.CountDocuments(ctx, bson.M{"_id": p.ID, "voters": voter})
	if err != nil {
		pollError(c, err)
		return
	}
	owner, err := a.owner(c)
	if err != nil {
		fail(c, 503, "Account service unavailable.")
		return
	}
	c.JSON(200, gin.H{"poll": p, "voted": count != 0, "owner": owner == p.Owner})
}

func (a *app) publish(p poll) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	payload, err := json.Marshal(p)
	if err == nil {
		err = a.redis.Publish(ctx, updates, payload).Err()
	}
	if err != nil {
		log.Printf("publish update: %v", err)
	}
}

func (a *app) vote(c *gin.Context) {
	var input struct{ Choice *int }
	if !parse(c, &input) {
		return
	}
	if input.Choice == nil || *input.Choice < 0 || *input.Choice >= 8 {
		fail(c, 400, "Choose a valid option.")
		return
	}
	id := c.Param("id")
	voter := fingerprint(a.viewer(c))
	slot := fmt.Sprintf("counts.%d", *input.Choice)
	ctx := c.Request.Context()
	// shortcut: voter fingerprints stay with the poll up to voteLimit; move to transactional vote records for larger polls.
	var p poll
	err := a.polls.FindOneAndUpdate(ctx, bson.M{
		"_id": id, "closed": false, "total": bson.M{"$lt": voteLimit},
		"voters": bson.M{"$ne": voter}, slot: bson.M{"$exists": true},
	}, bson.M{"$inc": bson.M{slot: 1, "total": 1, "version": 1}, "$push": bson.M{"voters": voter}},
		options.FindOneAndUpdate().SetReturnDocument(options.After).SetProjection(bson.M{"voters": 0})).Decode(&p)
	if errors.Is(err, mongo.ErrNoDocuments) {
		p, err := a.load(ctx, id)
		if err != nil {
			pollError(c, err)
			return
		}
		if *input.Choice >= len(p.Options) {
			fail(c, 400, "Choose a valid option.")
			return
		}
		fail(c, 409, "Poll closed, full, or already voted. Refresh to see your status.")
		return
	}
	if err != nil {
		pollError(c, err)
		return
	}
	a.publish(p)
	c.Status(204)
}

func (a *app) manage(c *gin.Context) {
	owner, ok := a.requireOwner(c)
	if !ok {
		return
	}
	var input struct{ Closed *bool }
	if !parse(c, &input) {
		return
	}
	if input.Closed == nil {
		fail(c, 400, "Choose whether to close the poll.")
		return
	}
	id := c.Param("id")
	ctx := c.Request.Context()
	var p poll
	err := a.polls.FindOneAndUpdate(ctx, bson.M{"_id": id, "owner": owner},
		bson.M{"$set": bson.M{"closed": *input.Closed}, "$inc": bson.M{"version": 1}},
		options.FindOneAndUpdate().SetReturnDocument(options.After).SetProjection(bson.M{"voters": 0})).Decode(&p)
	if err != nil {
		pollError(c, err)
		return
	}
	a.publish(p)
	c.Status(204)
}

func (a *app) watch(c *gin.Context) {
	select {
	case a.streamSlots <- struct{}{}:
		defer func() { <-a.streamSlots }()
	default:
		fail(c, 503, "Live results are busy. Try again shortly.")
		return
	}
	ctx := c.Request.Context()
	if os.Getenv("VERCEL") == "1" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
	}
	id := c.Param("id")
	signal := make(chan poll, 1)
	a.mu.Lock()
	if a.viewers[id] == nil {
		a.viewers[id] = make(map[chan poll]struct{})
	}
	a.viewers[id][signal] = struct{}{}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.viewers[id], signal)
		if len(a.viewers[id]) == 0 {
			delete(a.viewers, id)
		}
	}()
	refresh, cancel := context.WithTimeout(ctx, 5*time.Second)
	p, err := a.load(refresh, id)
	cancel()
	if errors.Is(err, mongo.ErrNoDocuments) {
		c.Header("Content-Type", "text/event-stream")
		c.SSEvent("deleted", gin.H{"deleted": true})
		return
	}
	if err != nil {
		pollError(c, err)
		return
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("X-Accel-Buffering", "no")
	writer := http.NewResponseController(c.Writer)
	flush := func() bool {
		err := writer.Flush()
		_ = writer.SetWriteDeadline(time.Time{})
		return err == nil
	}
	send := func(p poll) bool {
		_ = writer.SetWriteDeadline(time.Now().Add(10 * time.Second))
		c.SSEvent("poll", p)
		return flush()
	}
	if !send(p) {
		return
	}
	version := p.Version
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case p = <-signal:
			err = nil
		case <-tick.C:
			_ = writer.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := c.Writer.WriteString(": heartbeat\n\n"); err != nil {
				return
			}
			if !flush() {
				return
			}
			// Reconcile commits whose Redis notification was dropped.
			refresh, cancel := context.WithTimeout(ctx, 5*time.Second)
			p, err = a.load(refresh, id)
			cancel()
			if errors.Is(err, mongo.ErrNoDocuments) {
				c.SSEvent("deleted", gin.H{"deleted": true})
				flush()
				return
			}
		}
		if err == nil && p.Version > version {
			if p.Question == "" {
				_ = writer.SetWriteDeadline(time.Now().Add(10 * time.Second))
				c.SSEvent("deleted", gin.H{"deleted": true})
				flush()
				return
			}
			if !send(p) {
				return
			}
			version = p.Version
		}
	}
}

func Run(assets fs.FS) {
	hosted := os.Getenv("VERCEL") == "1"
	mongoURI := env("MONGO_URI", os.Getenv("MONGODB_URI"))
	redisURL := env("REDIS_URL", os.Getenv("KV_URL"))
	if hosted && (mongoURI == "" || redisURL == "") {
		log.Fatal("Configure MONGO_URI (or MONGODB_URI) and REDIS_URL (or KV_URL) before deploying")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db, err := mongo.Connect(options.Client().ApplyURI(env("MONGO_URI", env("MONGODB_URI", "mongodb://127.0.0.1:27017"))))
	if err != nil {
		log.Fatal(err)
	}
	if err := db.Ping(ctx, nil); err != nil {
		log.Fatal(err)
	}
	redisOptions, err := redis.ParseURL(env("REDIS_URL", env("KV_URL", "redis://127.0.0.1:6379")))
	if err != nil {
		log.Fatal(err)
	}
	cache := redis.NewClient(redisOptions)
	data := db.Database(env("MONGO_DATABASE", "pulsepoll"))
	a := &app{polls: data.Collection("polls"), users: data.Collection("users"),
		sessions: data.Collection("sessions"), redis: cache,
		secure:  hosted || os.Getenv("SECURE_COOKIES") == "true",
		viewers: make(map[string]map[chan poll]struct{}), streamSlots: make(chan struct{}, 256)}
	_, err = a.sessions.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "expires", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0),
	})
	if err != nil {
		log.Fatal(err)
	}
	_, err = a.polls.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "owner", Value: 1}, {Key: "created", Value: -1}, {Key: "_id", Value: -1}},
	})
	if err != nil {
		log.Fatal(err)
	}
	_, err = a.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "username", Value: 1}}, Options: options.Index().SetUnique(true).SetSparse(true),
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := cache.Ping(ctx).Err(); err != nil {
		log.Fatal(err)
	}
	sub := cache.Subscribe(context.Background(), updates)
	if _, err := sub.Receive(ctx); err != nil {
		log.Fatal(err)
	}
	go func() {
		for message := range sub.Channel() {
			var latest poll
			if json.Unmarshal([]byte(message.Payload), &latest) != nil {
				continue
			}
			a.mu.Lock()
			for viewer := range a.viewers[latest.ID] {
				snapshot := latest
				select {
				case pending := <-viewer:
					if pending.Version > snapshot.Version {
						snapshot = pending
					}
				default:
				}
				viewer <- snapshot
			}
			a.mu.Unlock()
		}
	}()

	gin.EnableJsonDecoderDisallowUnknownFields()
	r := gin.New()
	if err := r.SetTrustedProxies(nil); err != nil {
		log.Fatal(err)
	}
	r.Use(gin.Recovery())
	r.Use(func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "same-origin")
		c.Header("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; object-src 'none'; base-uri 'none'; style-src 'self'")
		if a.secure {
			c.Header("Strict-Transport-Security", "max-age=31536000")
		}
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.Header("Cache-Control", "no-store")
			if id := c.Param("id"); id != "" && !validToken(id) {
				fail(c, 404, "Poll not found.")
				return
			}
			if c.Request.Method != http.MethodGet {
				media, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
				if media != "application/json" || c.GetHeader("Sec-Fetch-Site") == "cross-site" {
					fail(c, 415, "Send a same-origin JSON request.")
					return
				}
				c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
			}
		}
		c.Next()
	})
	r.POST("/api/signup", a.account)
	r.POST("/api/login", a.account)
	r.POST("/api/logout", a.logout)
	r.GET("/api/session", func(c *gin.Context) {
		user, err := a.currentAccount(c)
		if err != nil {
			fail(c, 503, "Account service unavailable.")
			return
		}
		c.JSON(200, gin.H{"email": user.Email})
	})
	r.GET("/api/profile", a.profile)
	r.DELETE("/api/profile", a.deleteAccount)
	r.GET("/api/polls", a.list)
	r.POST("/api/polls", a.create)
	r.GET("/api/polls/:id", a.get)
	r.POST("/api/polls/:id/vote", a.vote)
	r.PATCH("/api/polls/:id", a.manage)
	r.DELETE("/api/polls/:id", a.deletePoll)
	r.GET("/api/polls/:id/live", a.watch)
	a.site(r, assets)
	r.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	server := &http.Server{Addr: ":" + env("PORT", "8080"), Handler: r,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func (a *app) site(r *gin.Engine, assets fs.FS) {
	index, err := fs.ReadFile(assets, "index.html")
	if err != nil {
		log.Fatal(err)
	}
	origin := strings.TrimRight(os.Getenv("PUBLIC_URL"), "/")
	if origin == "" && os.Getenv("VERCEL_ENV") == "production" {
		if domain := env("VERCEL_PROJECT_PRODUCTION_URL", os.Getenv("VERCEL_URL")); domain != "" {
			origin = "https://" + domain
		}
	}
	if origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
			parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || !a.secure {
			log.Fatal("PUBLIC_URL needs an HTTPS origin and SECURE_COOKIES=true")
		}
	}
	contact := os.Getenv("CONTACT_EMAIL")
	metrics := os.Getenv("ANALYTICS") == "true"
	page := func(c *gin.Context, status int, name, title, description string) {
		if origin == "" || name == "poll" || name == "thanks" || name == "profile" || status != 200 {
			c.Header("X-Robots-Tag", "noindex")
		}
		c.Header("Cache-Control", "no-cache")
		if metrics && c.Request.Method == http.MethodGet {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 100*time.Millisecond)
			key := "pulsepoll:pages:" + time.Now().UTC().Format("2006-01-02")
			_, _ = a.redis.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.HIncrBy(ctx, key, name, 1)
				pipe.Expire(ctx, key, 30*24*time.Hour)
				return nil
			})
			cancel()
		}
		replacer := strings.NewReplacer("__TITLE__", html.EscapeString(title),
			"__DESCRIPTION__", html.EscapeString(description), "__SOCIAL__", html.EscapeString(origin+"/social.png"),
			"__PAGE__", name, "__CONTACT__", html.EscapeString(contact))
		c.Data(status, "text/html; charset=utf-8", []byte(replacer.Replace(string(index))))
	}
	missing := func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			fail(c, 404, "Endpoint not found.")
			return
		}
		page(c, 404, "missing", "Page not found · PulsePoll", "This PulsePoll page could not be found.")
	}
	static, err := fs.Sub(assets, "assets")
	if err != nil {
		log.Fatal(err)
	}
	r.StaticFS("/assets", http.FS(static))
	r.StaticFileFS("/fonts/geist.woff2", "fonts/geist.woff2", http.FS(assets))
	r.StaticFileFS("/favicon.svg", "favicon.svg", http.FS(assets))
	r.StaticFileFS("/social.png", "social.png", http.FS(assets))
	r.GET("/", func(c *gin.Context) {
		page(c, 200, "home", "PulsePoll · Live polls", "Create a poll, share the link, and watch votes arrive live.")
	})
	pollPage := func(c *gin.Context) {
		if !validToken(c.Param("id")) {
			missing(c)
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()
		p, err := a.load(ctx, c.Param("id"))
		if errors.Is(err, mongo.ErrNoDocuments) {
			missing(c)
			return
		}
		if err != nil {
			page(c, 503, "unavailable", "Poll unavailable · PulsePoll", "Try again in a moment.")
			return
		}
		if c.FullPath() == "/p/:id/thanks" {
			page(c, 200, "thanks", "Vote confirmation · PulsePoll", "View your vote status and live poll results.")
			return
		}
		page(c, 200, "poll", p.Question+" · PulsePoll", "Vote and see live results on PulsePoll.")
	}
	r.GET("/p/:id", pollPage)
	r.GET("/p/:id/thanks", pollPage)
	r.GET("/profile", func(c *gin.Context) {
		page(c, 200, "profile", "Profile · PulsePoll", "Manage your PulsePoll account.")
	})
	r.GET("/privacy", func(c *gin.Context) {
		page(c, 200, "privacy", "Privacy · PulsePoll", "How PulsePoll handles accounts, votes, and cookies.")
	})
	r.GET("/terms", func(c *gin.Context) {
		page(c, 200, "terms", "Terms · PulsePoll", "Terms for using the PulsePoll demo.")
	})
	r.GET("/robots.txt", func(c *gin.Context) {
		if origin == "" {
			c.String(200, "User-agent: *\nDisallow: /\n")
			return
		}
		c.String(200, "User-agent: *\nDisallow: /api/\nDisallow: /p/\nSitemap: %s/sitemap.xml\n", origin)
	})
	r.GET("/sitemap.xml", func(c *gin.Context) {
		if origin == "" {
			c.Status(404)
			return
		}
		c.Data(200, "application/xml", []byte(fmt.Sprintf(
			`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>%[1]s/</loc></url><url><loc>%[1]s/privacy</loc></url><url><loc>%[1]s/terms</loc></url></urlset>`,
			html.EscapeString(origin))))
	})
	r.NoRoute(missing)
}
