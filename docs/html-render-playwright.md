# Playwright 1.58.0

`injected.js` is the decoded `source` export of `lib/generated/injectedScriptSource.js` from the published `playwright-core@1.58.0` package. It runs inside an isolated Chromium world for locator parsing and visibility checks. The version matches MaiBot's Playwright dependency and the managed Chromium revision in `browser_install.go`.

Update the artifact, notices, and browser revision together when the upstream Playwright dependency changes.
