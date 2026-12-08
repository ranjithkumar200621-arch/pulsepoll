# PulsePoll

Create a poll, share its link, and watch votes arrive live. Poll creators sign in to publish polls and close or reopen them. Guests vote without an account.

## Run locally

With Docker and Compose installed:

```sh
docker compose up --build
```

Open [localhost:8080](http://localhost:8080). MongoDB data persists in the Compose volume.

To run without Docker, start MongoDB and Redis, build the frontend with Node.js 22.12+, and run Go 1.26.11+ from the backend folder.

```sh
npm --prefix frontend ci
npm --prefix frontend run build
go run -buildvcs=false .
```

## Design decisions

- **React and Gin** run on one origin. Gin serves the built frontend, same-origin JSON endpoints, and result streams over Server-Sent Events.
- **MongoDB** holds accounts, expiring sessions, polls, and votes. A single atomic update checks that the poll is open and the browser has yet to vote, then increments the count. The account dashboard uses an indexed cursor.
- **Redis** broadcasts updated poll snapshots between Go replicas. Each replica subscribes once and pushes updates to viewers of that poll. A timed MongoDB refresh repairs missed Redis events. Redis also shares sign-in attempt limits across replicas.
- **Limits.** Guest voting is one vote per browser cookie. Clearing that cookie gives the browser a new identity. A poll supports up to 10,000 votes to bound the voter array. Higher-volume polls would need a separate vote collection with a unique voter index and transactional counting. Traffic capacity has yet to be load-tested.

## Smoke test

Run this against a local app. It creates a test account and poll.

```sh
node backend/smoke.mjs http://localhost:8080
```

Pass a second app URL to verify Redis fan-out between two Go instances sharing MongoDB and Redis.

## Public deployment

Build from the root Dockerfile. Provide `MONGO_URI`, `REDIS_URL`, and `SECURE_COOKIES=true` on a host with HTTPS. `MONGO_DATABASE` defaults to `pulsepoll` and `PORT` to `8080`. Configure the proxy to stream responses without buffering and allow connections idle for at least 30 seconds. Keep MongoDB and Redis private to the service.


### Site configuration

- `PUBLIC_URL`: canonical HTTPS origin. Generates the public sitemap and absolute social image URL. Without it the site sends `noindex` and asks crawlers to stay out.
- `CONTACT_EMAIL`: verified operator mailbox. The app shows a contact link when configured.
- `ANALYTICS=true`: counts daily page views by page type in Redis for 30 days. It stores no IP, account, poll ID, or tracking cookie in analytics. Operators can read the daily `pulsepoll:pages:YYYY-MM-DD` hash from private Redis.
- The service caps live result streams at 256 per replica. Sign-in limits apply per email and immediate network peer. At a reverse proxy, the peer limit is shared, so add per-client limiting at the proxy before increasing traffic.

### Launch checklist

| Check | PulsePoll behavior |
| --- | --- |
| Script in username | Registration accepts an email and password. React renders poll text as text, and the server escapes metadata. |
| Change an ID in the URL | Link holders can read polls. Owner checks protect changes. Unknown IDs return 404. |
| Admin route | Unknown path returns the custom 404. |
| Browser API keys | The frontend calls the same-origin API. Database credentials live in server environment variables. |
| AI prompt injection | PulsePoll has no AI feature. |
| Admin at signup | Signup rejects extra JSON fields. There is no admin role. |
| Edit price | There are no price fields. |
| Fake payment | There is no payment endpoint. |
| Redeem repeatedly | There is no redemption. Vote updates reject repeats from the same browser cookie atomically. |
| Negative order quantity | There are no orders. The vote endpoint validates the choice index. |
| Guess a login code | There are no login codes. Password sign-in is rate-limited. |
| Query the database | The API uses structured database filters. Keep MongoDB and Redis private. |
| Environment files in Git | Local environment files are excluded from Git and Docker build contexts. Audit history before publishing an existing repository. |
| Non-photo upload | There is no upload endpoint. |
| Custom 404 | Unknown paths and missing polls receive an HTTP 404 and a return link. |
| CTA above the fold | The home page leads with account creation, then the poll dashboard. |
| Page titles and descriptions | Home, individual polls, privacy, terms, and error pages have server-rendered metadata. |
| Social image and favicon | Shared Open Graph image with alt text and an SVG favicon. |
| Robots and sitemap | The sitemap lists home, privacy, and terms once the HTTPS origin is configured. Poll URLs stay out of indexing. |
| Image alt text and compression | The social graphic is an optimized PNG with Open Graph alt text. The app has no inline content images. |
| Mobile layouts and CTA | Responsive dashboard and a sticky mobile shortcut to the account form. |
| Loading and form errors | Loading, validation, and request failure feedback appears in the app. |
| Thank-you screen | A successful vote opens a confirmation page with live results. |
| Privacy, terms, and cookies | Demo disclosures and a dismissible notice for necessary cookies. The operator should review these before public use. |
| Analytics and contact | First-party aggregate analytics and a contact link are configurable. |

### Vercel

The Go preset builds React into the Go executable. Connect an Atlas database and a Redis service to the Vercel project. Configure their server-side connection strings as `MONGO_URI` (or `MONGODB_URI`) and `REDIS_URL` (or `KV_URL`). Redis must provide a TCP URI, typically `rediss://`, for Pub/Sub. Keep both credentials out of frontend variables.

Vercel enables secure cookies automatically. The public production origin comes from Vercel's system environment variables unless `PUBLIC_URL` is set. Live result streams rotate after 20 seconds in Vercel; the browser reconnects and reloads the current poll state. Set `CONTACT_EMAIL` to the operator mailbox if supplied.
