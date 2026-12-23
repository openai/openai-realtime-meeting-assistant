const assert = require('node:assert/strict')
const { execFileSync, spawn } = require('node:child_process')
const { createSocket } = require('node:dgram')
const { once } = require('node:events')
const { existsSync, mkdtempSync, rmSync } = require('node:fs')
const { createServer } = require('node:net')
const { tmpdir } = require('node:os')
const { dirname, join } = require('node:path')
const { test } = require('node:test')
const { setTimeout: delay } = require('node:timers/promises')
const { chromium } = require('playwright')

async function startServer(t, env = {}) {
  let cwd = join(__dirname, '..')
  let binary = process.env.MEETING_ASSISTANT_BIN
  if (!binary) {
    const dir = mkdtempSync(join(tmpdir(), 'meeting-test-'))
    t.after(() => rmSync(dir, { recursive: true, force: true }))
    binary = join(dir, 'meeting-assistant')
    execFileSync('go', ['build', '-o', binary, '.'], { cwd })
  } else if (existsSync(join(dirname(binary), 'index.html'))) {
    cwd = dirname(binary)
  }
  const listener = createServer().listen(0, '127.0.0.1')
  await once(listener, 'listening')
  const addr = `127.0.0.1:${listener.address().port}`
  const url = `http://${addr}`
  listener.close()
  await once(listener, 'close')
  const server = spawn(binary, ['-addr', addr], { cwd, stdio: 'inherit', env: { PATH: process.env.PATH, ...env } })
  t.after(() => server.kill())
  await once(server, 'spawn')
  for (let attempt = 0; attempt < 100; attempt++) {
    if (server.exitCode !== null) throw new Error('Meeting server exited before the test')
    try {
      const response = await fetch(url)
      await response.text()
      if (response.ok) return url
    } catch {
      // Wait until the server is listening.
    }
    await delay(100)
  }
  throw new Error('Meeting server did not start')
}

async function joinRoom(page) {
  await page.click('#join')
  await page.waitForFunction(() => document.querySelectorAll('.card').length === 5)
  await page.locator('.card').first().click()
  await page.getByRole('dialog').waitFor()
  await page.keyboard.press('Escape')
  await page.getByRole('dialog').waitFor({ state: 'detached' })
}

async function expectRemoteMedia(page) {
  await page.waitForFunction(() => {
    const video = document.querySelector('#videoStack video:not(#localVideo)')
    return (
      video?.videoWidth &&
      ['audio', 'video'].every(kind =>
        video.srcObject.getTracks().some(track => track.kind === kind && !track.muted && track.readyState === 'live')
      )
    )
  })
}

async function leaveRoom(page) {
  await page.evaluate(() => {
    window.savedTracks = document.querySelector('#localVideo').srcObject.getTracks()
  })
  await page.click('#leave')
  await page.waitForFunction(
    () =>
      !document.querySelector('#localVideo').srcObject &&
      window.savedTracks.every(track => track.readyState === 'ended') &&
      !document.querySelector('#join').disabled
  )
}

async function startBrowser(t) {
  const browser = await chromium.launch({
    args: [
      '--use-fake-device-for-media-stream',
      '--use-fake-ui-for-media-stream',
      '--autoplay-policy=no-user-gesture-required'
    ]
  })
  t.after(() => browser.close())
  return browser
}

test('two participants exchange media, view cards, leave and rejoin', async t => {
  const url = await startServer(t)
  const browser = await startBrowser(t)
  const errors = []
  const pages = await Promise.all(
    [1, 2].map(async () => {
      const page = await browser.newPage({ permissions: ['camera', 'microphone'] })
      page.on('pageerror', error => errors.push(error.message))
      await page.goto(url)
      assert.equal(await page.locator('.column').count(), 4)
      return page
    })
  )
  await Promise.all(pages.map(joinRoom))
  for (const page of pages) {
    assert.deepEqual(await page.evaluate(() => pc.getConfiguration().iceServers), [])
  }
  await Promise.all(pages.map(expectRemoteMedia))
  await leaveRoom(pages[1])
  await pages[0].locator('#videoStack video:not(#localVideo)').waitFor({ state: 'detached' })
  await joinRoom(pages[1])
  await Promise.all(pages.map(expectRemoteMedia))
  await Promise.all(pages.map(leaveRoom))
  assert.deepEqual(errors, [])
})

test('a failed configuration can be retried and STUN is opt-in', async t => {
  // Observe a binding request without sending any packets to a public STUN service.
  const socket = createSocket('udp4')
  t.after(() => socket.close())
  socket.bind(0, '127.0.0.1')
  await once(socket, 'listening')
  const stun = `stun:127.0.0.1:${socket.address().port}`
  const url = await startServer(t, { BROWSER_STUN_URLS: stun })
  const browser = await startBrowser(t)
  const page = await browser.newPage({ permissions: ['camera', 'microphone'] })
  await page.goto(url)
  await page.route('**/ice-servers', route => route.fulfill({ status: 503 }), { times: 1 })
  await page.click('#join')
  await page.getByText('Could not load the meeting network settings. Please try again.').waitFor()
  assert.equal(await page.evaluate(() => localVideo.srcObject), null)
  assert.equal(await page.isEnabled('#join'), true)

  const [[packet]] = await Promise.all([
    once(socket, 'message', { signal: AbortSignal.timeout(15000) }),
    joinRoom(page)
  ])
  assert.equal(packet.readUInt16BE(0), 1) // Binding request
  assert.equal(packet.readUInt32BE(4), 0x2112a442) // STUN magic cookie
  await page.waitForFunction(() => pc.connectionState === 'connected')
  assert.deepEqual(await page.evaluate(() => pc.getConfiguration().iceServers.flatMap(s => s.urls)), [stun])
  await leaveRoom(page)
})
