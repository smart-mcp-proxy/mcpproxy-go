# Demo asset pipeline

Regenerates the README hero banner and the (web-UI-only) demo GIF. Run from repo root.

1. `scripts/demo/render-banner.sh`            # docs/social.html (+ docs/logo.svg) -> docs/social.png
2. Boot a demo mcpproxy and capture the web UI:
   - A small fleet works best: four trusted stdio servers (`everything`, `time`,
     `memory`, `sequential-thinking` with `"quarantined": false`) and one
     quarantined server (`fetch`) for the review beat.
   - Drive a couple of agent runs over `/mcp` with an `X-MCPProxy-Run` header,
     including one failing call and one call to the quarantined server, so the
     sessions view and failure timeline have content. Make the last call just
     before recording so Home's recent activity shows agent calls.
   ```
   cd scripts/demo
   ln -sfn ../../e2e/playwright/node_modules ./node_modules
   MCPPROXY_BASE_URL=http://127.0.0.1:18082 MCPPROXY_API_KEY=<key> \
   DEMO_SESSION=<work session id with a failure> DEMO_REVIEW_SERVER=fetch \
     ./node_modules/.bin/playwright test --config=playwright.config.ts
   ```
   # produces /tmp/demo-webui/<test>/video.webm for the 4 beats:
   # Home → Servers, Tools, Sessions → failure timeline, quarantined server review.
   # DEMO_THEME=light|dark (default dark); DEMO_CHROME=<path> to use another Chromium.
3. `scripts/demo/build-demo.sh`               # stitches the 4 web beats -> docs/demo.gif + docs/demo.webp

The macOS tray menu and native app are shown as **static screenshots** in the README
(`docs/screenshot-macos-tray.png`, `docs/screenshot-macos-activity.png`), not in the GIF.

All outputs are committed under docs/. social.png is also uploaded manually to
GitHub Settings -> Social preview (one-time, cannot be scripted).
