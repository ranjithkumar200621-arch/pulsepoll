import assert from 'node:assert/strict'

const [primary = 'http://localhost:8080', second = primary] = process.argv.slice(2)
const owner = {}
const guest = {}
let stream

async function request(jar, path, status, data, method = data ? 'POST' : 'GET', base = primary) {
  const response = await fetch(base + '/api' + path, {
    method,
    headers: {
      Cookie: Object.entries(jar).map(([key, value]) => key + '=' + value).join('; '),
      ...(data && { 'Content-Type': 'application/json' }),
    },
    body: data && JSON.stringify(data),
    signal: AbortSignal.timeout(5000),
  })
  for (const header of response.headers.getSetCookie()) {
    const [key, value] = header.split(';', 1)[0].split('=')
    jar[key] = value
  }
  if (Array.isArray(status)) {
    assert.ok(status.includes(response.status), path)
    return response.status
  }
  assert.equal(response.status, status, path)
  return status === 204 ? undefined : response.json()
}

try {
  const credentials = { email: 'test-' + crypto.randomUUID() + '@example.test', password: 'test-password' }
  const username = 'test_' + crypto.randomUUID().replaceAll('-', '').slice(0, 14)
  const input = { question: 'Where should we meet?', options: ['Library', 'Cafe'] }
  await request(guest, '/polls', 401, input)
  await request(guest, '/signup', 400, { ...credentials, role: 'admin' })
  await request(guest, '/admin', 404)
  await request(guest, '/polls/invalid-id', 404)
  await request(owner, '/signup', 400, { ...credentials, username: '1 invalid' })
  await request(owner, '/signup', 200, { ...credentials, username: username.toUpperCase() })
  await request({}, '/profile', 401)
  assert.equal((await request(owner, '/profile', 200)).username, username)
  await request(owner, '/polls', 400, { ...input, options: ['Cafe', ' cafe '] })
  const poll = await request(owner, '/polls', 201, input)
  const path = '/polls/' + poll.id
  assert.equal((await request(owner, '/polls', 200)).polls[0].id, poll.id)
  assert.equal((await request(owner, path, 200)).owner, true)
  assert.equal((await request(guest, path, 200)).voted, false)
  assert.equal((await fetch(second + '/p/' + poll.id)).status, 200)

  const response = await fetch(second + '/api' + path + '/live', { signal: AbortSignal.timeout(12000) })
  assert.equal(response.status, 200)
  stream = response.body.pipeThrough(new TextDecoderStream()).getReader()
  let buffer = ''
  async function snapshot() {
    while (!buffer.includes('\n\n')) {
      const { value, done } = await stream.read()
      assert.equal(done, false)
      buffer += value
    }
    const end = buffer.indexOf('\n\n')
    const event = buffer.slice(0, end)
    buffer = buffer.slice(end + 2)
    return JSON.parse(event.split('\n').find(line => line.startsWith('data:')).slice(5))
  }

  assert.deepEqual((await snapshot()).counts, [0, 0])
  await request(guest, path + '/vote', 400, { choice: 2 })
  const simultaneous = await Promise.all([
    request(guest, path + '/vote', [204, 409], { choice: 0 }),
    request(guest, path + '/vote', [204, 409], { choice: 0 }, 'POST', second),
  ])
  assert.deepEqual(simultaneous.sort(), [204, 409])
  assert.deepEqual((await snapshot()).counts, [1, 0])
  await request(guest, path + '/vote', 409, { choice: 1 })
  assert.equal((await request(guest, path, 200)).voted, true)
  await request(guest, path, 401, { closed: true }, 'PATCH')
  const other = {}
  const otherCredentials = { ...credentials, email: 'other-' + credentials.email }
  await request(other, '/signup', 409, { ...otherCredentials, username })
  await request(other, '/signup', 200, { ...otherCredentials, username: username + '_alt' })
  await request(other, path, 404, { closed: true }, 'PATCH')
  await request(other, path, 404, {}, 'DELETE')
  await request(owner, path, 204, { closed: true }, 'PATCH')
  assert.equal((await snapshot()).closed, true)
  await request({}, path + '/vote', 409, { choice: 1 })
  await request(owner, path, 204, { closed: false }, 'PATCH')
  assert.equal((await snapshot()).closed, false)
  await request(owner, '/logout', 204, {})
  await request(owner, path, 401, { closed: true }, 'PATCH')
  await request(owner, '/login', 200, credentials)
  await request(owner, path, 204, {}, 'DELETE')
  assert.deepEqual(await snapshot(), { deleted: true })
  assert.equal((await fetch(second + '/p/' + poll.id)).status, 404)
  const retained = await request(owner, '/polls', 201, input)
  const otherSession = {}
  await request(otherSession, '/login', 200, credentials)
  await request(owner, '/profile', 400, { reason: ' ', password: credentials.password }, 'DELETE')
  await request(owner, '/profile', 403, { reason: 'Testing account cleanup', password: 'incorrect' }, 'DELETE')
  await request(owner, '/profile', 204, { reason: 'Testing account cleanup', password: credentials.password }, 'DELETE')
  await request(otherSession, '/profile', 401)
  await request(otherSession, '/polls/' + retained.id, 404)
  await request(owner, '/login', 401, credentials)
  console.log('Passed: signup, unique usernames, profiles, live voting, owner-only poll deletion, account deletion, and session revocation.')
} finally {
  await stream?.cancel()
}
