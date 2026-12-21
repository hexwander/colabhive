# ColabHive Browser Connector (Chrome / Edge MV3)

This extension lets ColabHive allocate G4 / H100 / A100 runtimes through the **real, signed-in Google Colab page** (the same gRPC/CreateAssignment flow the Colab web UI uses). It is optional: ColabHive keeps its OAuth-only `/tun/m/assign` channel as a fallback.

## Security model

- The extension runs a page agent (`agent.js`) in the MAIN world of `https://colab.research.google.com` only.
- It drives the page's real **Connect** button and runtime-type dialog, and reads the page's own gRPC responses.
- Google cookies are **never** read or sent to ColabHive. Only the allocated runtime's `endpoint` and `runtime_proxy` token/URL are returned over the authenticated bridge WebSocket.
- Pairing codes are single-use and short-lived. A dropped connection requires a new pairing code.
- The page agent refuses to delete any runtime it did not itself create in the current page session.

## Install (unpacked)

1. Open `chrome://extensions` (Chrome) or `edge://extensions` (Edge).
2. Enable **Developer mode**.
3. Click **Load unpacked** and select this `browser-extension/` directory.
4. Keep one `https://colab.research.google.com/...` notebook tab open and signed in to the Google account you want ColabHive to use. Reload any Colab tabs that were already open before installing the extension so its content script is injected.

## Pair with ColabHive

1. Start ColabHive (`colabhive serve` or the desktop app) and add at least one Google Colab account.
2. Click the **ColabHive Browser Connector** extension icon.
3. The popup automatically discovers local ColabHive, lists your Colab accounts, and shows **一键连接（无需配对码）**. Select the account signed in to this browser and click it.
4. The extension requests a hidden single-use token from `POST /api/v1/browser-bridge/local/pair`, connects, and **automatically opens/keeps a `colab.research.google.com/notebooks/empty.ipynb` tab**. When multiple Google accounts are signed in to the same browser profile, it probes `?authuser=0..5` with a lightweight DOM identity command, picks the index matching the selected ColabHive account, and caches the email → index mapping. It also injects the page agent into an already-open Colab tab and re-opens the notebook if it was closed before a grab.
5. When the badge shows **Connected**, ColabHive will prefer the browser channel for high-tier GPU allocations on that account. The account card in **Accounts & Pool** also shows **Browser online**.

> Keep the browser window open while grabbing. The Colab tab is maintained automatically by the extension; sign in to the target Google account once in that browser profile. The popup does not read Google cookies; the account list comes from the ColabHive account pool, and the Colab page email is used only to verify the binding when available.
>
> Local one-click connect requires the extension and ColabHive on the same machine in keyless local mode (default, no Admin Token, not `--mode cloud`). For a remote/Cloud server, run `colabhive browser-host --server <url> --account-email <email>` on the machine with the browser instead of using the extension popup.

## Multiple accounts

One browser profile maps to one signed-in Google account. For multiple accounts, use separate Chrome/Edge profiles (or separate browser instances) and pair each profile separately. Do not pair two tabs signed into different accounts in the same profile.

For the desktop CDP host (`colabhive browser-host`), the default browser profile directory is derived per account (`~/.colabhive/browser-profiles/<account>-<hash>`) so switching accounts does not reuse another account's Google session; pass `--profile-dir` to override it.

## Limitations

- The browser must stay open, signed in, and keep a Colab notebook tab available while grabbing.
- Chrome may throttle background tabs; keep the Colab tab in a normal window.
- Google Colab caps high-tier GPUs (G4/H100/A100) at one active session per account at peak; the page agent pre-checks active sessions and fails closed instead of creating a second one.
- Google ToS / rate limits apply. Keep pairing and usage user-driven; do not run high-frequency multi-account abuse.
- If a job is cancelled after Colab commits an assignment, the agent asks the page to delete only that just-created endpoint; if deletion cannot be verified, it reports the error rather than touching unrelated sessions.

## Development

`agent.js` is a copy of `internal/browserbridge/assets/colab-page-agent.js`; a Go test enforces that both files stay byte-identical. The canonical page agent is shared with the desktop CDP host (`colabhive browser-host`).
