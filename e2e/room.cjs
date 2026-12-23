const assert = require('node:assert/strict')
const { execFileSync, spawn } = require('node:child_process')
const { once } = require('node:events')
const { existsSync, mkdtempSync, rmSync } = require('node:fs')
const { createServer } = require('node:net')
const { tmpdir } = require('node:os')
const { dirname, join } = require('node:path')
const { test } = require('node:test')
const { setTimeout: delay } = require('node:timers/promises')
const { chromium } = require('playwright')

async function startServer(t) {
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
  const server = spawn(binary, ['-addr', addr], { cwd, stdio: 'inherit', env: { PATH: process.env.PATH } })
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

test('two participants exchange media, view cards, leave and rejoin', async t => {
  const url = await startServer(t)
  const browser = await chromium.launch({
    args: [
      '--use-fake-device-for-media-stream',
      '--use-fake-ui-for-media-stream',
      '--autoplay-policy=no-user-gesture-required'
    ]
  })
  t.after(() => browser.close())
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
  await Promise.all(pages.map(expectRemoteMedia))
  await leaveRoom(pages[1])
  await pages[0].locator('#videoStack video:not(#localVideo)').waitFor({ state: 'detached' })
  await joinRoom(pages[1])
  await Promise.all(pages.map(expectRemoteMedia))
  await Promise.all(pages.map(leaveRoom))
  assert.deepEqual(errors, [])
})
