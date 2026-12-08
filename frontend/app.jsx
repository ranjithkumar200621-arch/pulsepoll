import React, { useEffect, useState } from 'react'
import { createRoot } from 'react-dom/client'
import './style.css'

const root = document.getElementById('root')
const { page, contact } = root.dataset

async function api(path, method = 'GET', data = {}) {
  const request = method === 'GET' ? {} : {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(data),
  }
  const response = await fetch('/api' + path, request)
  if (response.status === 204) return
  const result = await response.json()
  if (!response.ok) throw new Error(result.error || 'Request failed.')
  return result
}

function useAction() {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  async function run(action) {
    setBusy(true)
    setError('')
    try {
      await action()
    } catch (err) {
      setError(err.message)
    } finally {
      setBusy(false)
    }
  }
  return { busy, error, run }
}

function ErrorMessage({ children }) {
  return children ? <p className="error" role="alert">{children}</p> : null
}

function Account({ onEmail, signup, setSignup }) {
  const { busy, error, run } = useAction()
  function submit(event) {
    event.preventDefault()
    const data = Object.fromEntries(new FormData(event.currentTarget))
    if (!signup) delete data.username
    run(async () => {
      await api(signup ? '/signup' : '/login', 'POST', data)
      const { email } = await api('/session')
      if (!email) throw new Error('PulsePoll could not save your sign-in. Open this page in a regular browser tab with cookies enabled, then sign in.')
      onEmail(email)
    })
  }
  return <section className="card" id="account">
    <h2>{signup ? 'Create your account' : 'Sign in to create a poll'}</h2>
    <form onSubmit={submit}>
      <label>Email<input name="email" type="email" autoComplete="email" required maxLength={254} /></label>
      {signup && <label>Username<input name="username" autoComplete="username" autoCapitalize="none"
        required minLength={3} maxLength={24} pattern="[A-Za-z][A-Za-z0-9_]{2,23}"
        aria-describedby="username-hint" />
        <small id="username-hint" className="muted">3–24 letters, numbers, or underscores. Start with a letter.</small>
      </label>}
      <label>Password<input name="password" type="password" minLength={signup ? 8 : undefined} maxLength={72}
        aria-describedby={signup ? 'password-hint' : undefined}
        autoComplete={signup ? 'new-password' : 'current-password'} required />
        {signup && <small id="password-hint" className="muted">Use at least 8 characters.</small>}
      </label>
      <ErrorMessage>{error}</ErrorMessage>
      <button disabled={busy}>{signup ? 'Create account' : 'Sign in'}</button>
    </form>
    <button className="text-button" onClick={() => setSignup(!signup)} disabled={busy}>
      {signup ? 'Already have an account? Sign in' : 'New here? Create an account'}
    </button>
  </section>
}

function Dashboard() {
  const [options, setOptions] = useState(['', ''])
  const [page, setPage] = useState({ polls: [], next: '' })
  const [listError, setListError] = useState('')
  const { busy, error, run } = useAction()

  useEffect(() => {
    let active = true
    api('/polls').then(data => active && setPage(data))
      .catch(err => active && setListError(err.message))
    return () => { active = false }
  }, [])

  function createPoll(event) {
    event.preventDefault()
    const question = new FormData(event.currentTarget).get('question')
    run(async () => {
      const poll = await api('/polls', 'POST', { question, options })
      location.assign('/p/' + poll.id)
    })
  }

  return <div className="dashboard">
    <section className="card">
      <h2>Create a poll</h2>
      <form onSubmit={createPoll}>
        <label>Question<input placeholder="What should we do next?" name="question" required maxLength={160} /></label>
        {options.map((option, i) => <label key={i}>Option {i + 1}
          <input required maxLength={80} value={option} onChange={event => {
            setOptions(options.map((value, index) => index === i ? event.target.value : value))
          }} />
        </label>)}
        <div className="actions">
          {options.length < 8 && <button className="secondary" type="button"
            onClick={() => setOptions([...options, ''])}>Add option</button>}
          {options.length > 2 && <button className="secondary" type="button"
            onClick={() => setOptions(options.slice(0, -1))}>Remove last</button>}
        </div>
        <ErrorMessage>{error}</ErrorMessage>
        <button disabled={busy}>Publish poll</button>
      </form>
    </section>
    <section className="card">
      <h2>Your polls</h2>
      <ErrorMessage>{listError}</ErrorMessage>
      {page.polls.length === 0 && !listError && <p className="muted">Published polls appear here.</p>}
      <ul className="poll-list">{page.polls.map(poll => <li key={poll.id}>
        <a href={'/p/' + poll.id}>{poll.question}</a>
        <span className="muted">{poll.closed ? 'Closed' : 'Open'} · {poll.total} votes</span>
      </li>)}</ul>
      {page.next && <button className="secondary" disabled={busy} onClick={() => run(async () => {
        const next = await api('/polls?before=' + encodeURIComponent(page.next))
        setPage({ polls: [...page.polls, ...next.polls], next: next.next })
      })}>Load more</button>}
    </section>
  </div>
}

function Poll({ id, email }) {
  const path = '/polls/' + encodeURIComponent(id)
  const [poll, setPoll] = useState(null)
  const [voted, setVoted] = useState(false)
  const [owner, setOwner] = useState(false)
  const [choice, setChoice] = useState(null)
  const [connected, setConnected] = useState(false)
  const [copyStatus, setCopyStatus] = useState('')
  const [loadError, setLoadError] = useState('')
  const { busy, error, run } = useAction()

  useEffect(() => {
    let active = true
    let stream
    api(path).then(data => {
      if (!active) return
      setPoll(data.poll)
      setVoted(data.voted)
      setOwner(data.owner)
      stream = new EventSource('/api' + path + '/live')
      stream.addEventListener('poll', event => {
        setConnected(true)
        const update = JSON.parse(event.data)
        setPoll(current => update.version >= current.version ? update : current)
      })
      stream.addEventListener('deleted', () => {
        stream.close()
        setLoadError('This poll was deleted.')
      })
      stream.onerror = () => setConnected(false)
    }).catch(err => active && setLoadError(err.message))
    return () => { active = false; stream?.close() }
  }, [path, email])

  async function copy() {
    try {
      await navigator.clipboard.writeText(location.origin + '/p/' + id)
      setCopyStatus('Link copied.')
    } catch {
      const link = document.getElementById('share-link')
      link.focus()
      link.select()
      setCopyStatus('Link selected. Copy it to share.')
    }
  }

  if (loadError) return <section className="card"><ErrorMessage>{loadError}</ErrorMessage></section>
  if (!poll) return <p role="status">Loading poll…</p>
  return <article className="card poll-card">
    <div className="poll-status">
      <span className={connected && !poll.closed ? 'status live' : 'status'}>
        {poll.closed ? 'Closed' : connected ? 'Live' : 'Connecting…'}
      </span>
      <span className="muted">{poll.total} {poll.total === 1 ? 'vote' : 'votes'}</span>
    </div>
    <h1>{poll.question}</h1>
    <form onSubmit={event => {
      event.preventDefault()
      run(async () => {
        try {
          await api(path + '/vote', 'POST', { choice })
          if (page === 'thanks') setVoted(true)
          else location.assign('/p/' + id + '/thanks')
        } catch (err) {
          const latest = await api(path)
          setVoted(latest.voted)
          setPoll(current => latest.poll.version >= current.version ? latest.poll : current)
          throw err
        }
      })
    }}>
      <fieldset disabled={busy || voted || poll.closed || poll.total >= 10000}>
        <legend className="sr-only">Choose an option</legend>
        {poll.options.map((option, i) => {
          const percent = poll.total ? Math.round(100 * poll.counts[i] / poll.total) : 0
          return <label className="result" key={option}>
            <span className="result-label">
              <input type="radio" name="choice" checked={choice === i} onChange={() => setChoice(i)} />
              <span>{option}</span><strong>{percent}%</strong>
            </span>
            <meter min="0" max="100" value={percent} aria-label={option + ' vote share'} />
          </label>
        })}
      </fieldset>
      <ErrorMessage>{error}</ErrorMessage>
      {voted ? <section className="thanks" role="status">
        <h2>Thanks for voting</h2><p>Your vote is recorded. Live results stay on this page.</p>
      </section> :
        !poll.closed && (poll.total >= 10000 ? <p className="muted">This poll reached its vote limit.</p> :
          <button disabled={busy || choice === null}>Cast vote</button>)}
    </form>
    <div className="share">
      <label htmlFor="share-link">Share this poll</label>
      <div className="actions">
        <input id="share-link" value={location.origin + '/p/' + id} readOnly />
        <button className="secondary" onClick={copy}>Copy link</button>
      </div>
      <span className="muted" role="status">{copyStatus}</span>
    </div>
    {owner && <div className="actions owner-actions"><button className="secondary" disabled={busy} onClick={() => run(async () => {
      await api(path, 'PATCH', { closed: !poll.closed })
      const latest = await api(path)
      setPoll(current => latest.poll.version >= current.version ? latest.poll : current)
    })}>{poll.closed ? 'Reopen poll' : 'Close poll'}</button>
      <button className="danger" disabled={busy} onClick={() => {
        if (!window.confirm('Permanently delete this poll and its votes?')) return
        run(async () => {
          await api(path, 'DELETE')
          location.replace('/')
        })
      }}>Delete poll</button>
    </div>}
  </article>
}

function Profile({ email }) {
  const [account, setAccount] = useState(null)
  const { busy, error, run } = useAction()
  useEffect(() => {
    if (email) run(async () => setAccount(await api('/profile')))
  }, [email])
  return <section className="card profile">
    <h1>Profile</h1>
    <ErrorMessage>{error}</ErrorMessage>
    {email === '' && <a href="/?signin">Sign in to view your profile</a>}
    {email !== '' && !account && !error && <p role="status">Loading profile…</p>}
    {account && <>
      <dl>
        <dt>Email</dt><dd>{account.email}</dd>
        <dt>Username</dt><dd>{account.username || 'Not set'}</dd>
        {account.created && new Date(account.created).getFullYear() > 1 && <>
          <dt>Joined</dt><dd>{new Date(account.created).toLocaleDateString()}</dd>
        </>}
      </dl>
      <details open={account.deleting || undefined}>
        <summary>Delete account</summary>
        <p>This permanently deletes your account, your polls, and the results for those polls. Your reason is required for confirmation and is not saved.</p>
        <form onSubmit={event => {
          event.preventDefault()
          if (!window.confirm('Permanently delete your account and all polls you created?')) return
          const data = Object.fromEntries(new FormData(event.currentTarget))
          run(async () => {
            await api('/profile', 'DELETE', data)
            location.replace('/')
          })
        }}>
          <label>Reason for leaving<textarea name="reason" rows={3} required maxLength={500} /></label>
          <label>Confirm password<input name="password" type="password" autoComplete="current-password" required maxLength={72} /></label>
          <button className="danger" disabled={busy}>{busy ? 'Deleting…' : 'Permanently delete account'}</button>
        </form>
      </details>
    </>}
  </section>
}

function Info() {
  const privacy = page === 'privacy'
  if (page === 'missing' || page === 'unavailable') return <section className="card">
    <h1>{page === 'missing' ? 'Page not found' : 'Poll unavailable'}</h1>
    <p>{page === 'missing' ? 'Check the link or return to PulsePoll.' : 'Try opening the poll again in a moment.'}</p>
    <a href="/">Back to PulsePoll</a>
  </section>
  return <section className="card">
    <h1>{privacy ? 'Privacy' : 'Terms'}</h1>
    {privacy ? <>
      <p>PulsePoll stores creator email addresses, usernames, hashed passwords, polls, and vote totals. A stored browser identifier helps prevent repeat votes from the same browser. Creators can delete their account and polls from their profile.</p>
      <p>Cookies keep you signed in and remember your voting browser. The site can count page visits in aggregate without storing IP addresses or individual browsing histories in analytics. PulsePoll includes no third-party analytics scripts.</p>
      <p>Anyone with a poll link can view that poll. Avoid putting private information in questions or answers.</p>
    </> : <>
      <p>PulsePoll is a demo for informal polls. Only post content you have permission to share.</p>
      <p>Use the app without interfering with other people’s access or trying to manipulate the results. Browser cookies limit repeat voting, so results are unsuitable for binding decisions.</p>
    </>}
    {contact && <p>Contact <a href={'mailto:' + contact}>{contact}</a> for questions about this service.</p>}
  </section>
}

function Footer() {
  const [notice, setNotice] = useState(() => {
    try { return sessionStorage.getItem('cookie-notice') !== 'seen' } catch { return true }
  })
  return <footer className="shell">
    <a href="/privacy">Privacy</a>
    <a href="/terms">Terms</a>
    {contact && <a href={'mailto:' + contact}>Contact</a>}
    {notice && <aside className="cookie-notice" aria-label="Cookie notice">
      <p>PulsePoll uses cookies to sign you in and remember votes. <a href="/privacy">Cookie details</a></p>
      <button className="secondary" onClick={() => {
        try { sessionStorage.setItem('cookie-notice', 'seen') } catch { /* Storage is optional. */ }
        setNotice(false)
      }}>Dismiss</button>
    </aside>}
  </footer>
}

function Intro() {
  return <div className="intro">
    <h1>Put it<br className="hero-break" /> to a vote.</h1>
    <p>Create a poll, share the link, and see where everyone lands.</p>
    <figure className="poll-preview">
      <figcaption>Example poll <span>24 votes</span></figcaption>
      <h2>What should we review next?</h2>
      <div><span>Practice questions</span><strong>71%</strong></div>
      <meter min="0" max="100" value="71" aria-label="Practice questions vote share" />
      <div><span>Key concepts</span><strong>29%</strong></div>
      <meter min="0" max="100" value="29" aria-label="Key concepts vote share" />
    </figure>
  </div>
}

function App() {
  const [email, setEmail] = useState(null)
  const [signup, setSignup] = useState(() => !new URLSearchParams(location.search).has('signin'))
  const [signedOut, setSignedOut] = useState(false)
  const { busy, error, run } = useAction()
  const id = page === 'poll' || page === 'thanks' ? location.pathname.split('/')[2] : ''
  useEffect(() => { run(async () => setEmail((await api('/session')).email)) }, [])

  return <>
    <header><nav className="shell">
      <a className="brand" href="/"><span className="brand-dot" aria-hidden="true" />PulsePoll</a>
      <div className="actions account-nav">
      {email && <a href="/profile">Profile</a>}
      {email !== null && <button className="secondary account-button"
        data-signed-in={Boolean(email)} data-confirmed={!email && signedOut}
        aria-busy={busy} aria-disabled={busy} onClick={() => {
        if (busy) return
        if (email) {
          run(async () => {
            await api('/logout', 'POST')
            if (page !== 'home') {
              location.replace('/?signin')
              return
            }
            setSignup(false)
            setSignedOut(true)
            setEmail('')
            window.scrollTo(0, 0)
          })
        } else if (page === 'home') {
          setSignup(false)
          document.querySelector('#account input')?.focus()
        } else {
          location.assign('/?signin')
        }
      }}>
        <span className="account-icons" aria-hidden="true"><span>↪</span><span>↩</span></span>
        <span className="account-action" key={email ? 'out' : 'in'}>
          {email ? busy ? 'Signing out…' : 'Sign out' : 'Sign in'}
        </span>
      </button>}
      </div>
    </nav></header>
    <main className="shell">
      <ErrorMessage>{error}</ErrorMessage>
      {id ? <Poll id={id} email={email} /> : page === 'profile' ? <Profile email={email} /> : page !== 'home' ? <Info /> : <>
        {email ? <><h1 className="workspace-title">Poll workspace</h1><Dashboard /></> :
          <div className="welcome">
            <Intro />
            {email === null ? !error && <p role="status">Loading account…</p> :
              <Account onEmail={setEmail} signup={signup} setSignup={setSignup} />}
          </div>}
        {email === '' && <a className="mobile-cta" href="#account" onClick={event => {
          event.preventDefault()
          document.querySelector('#account input')?.focus()
        }}>Start a poll</a>}
      </>}
    </main>
    <Footer />
  </>
}

root.addEventListener('click', event => {
  const control = event.target.closest('button:not(:disabled, [aria-disabled="true"]), .mobile-cta')
  if (!control || matchMedia('(prefers-reduced-motion: reduce)').matches) return
  control.getAnimations().find(animation => animation.id === 'button-press')?.cancel()
  control.animate([
    { scale: .97 },
    { scale: 1.035, offset: .55 },
    { scale: 1 },
  ], { id: 'button-press', duration: 210, easing: 'ease-out' })
}, { capture: true })

createRoot(root).render(<App />)
