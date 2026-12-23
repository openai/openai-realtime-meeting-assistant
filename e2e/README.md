# Browser smoke test

From the repository root, with Go, Opus, pkg-config and Node.js 22+ installed, run

```sh
npm ci --prefix e2e
npm --prefix e2e run install-browser
npm --prefix e2e test
```

The test builds a temporary binary or uses the absolute path in
`MEETING_ASSISTANT_BIN`. It starts a local server on an ephemeral loopback port without
API credentials and drives two isolated Chromium sessions using synthetic
camera and microphone input. No OpenAI API calls are made.
