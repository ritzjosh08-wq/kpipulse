# Recording the 45-second demo

This is a shot list for `docs/demo.gif`, the clip at the top of the README. Record it against the live demo, or against `go run ./cmd/kpipulse -demo` locally, which looks the same apart from the public-demo banner.

## Setup

- **Window.** 1280 × 800 browser window, dark theme, zoom 100%, bookmarks bar hidden.
- **Warm-up.** Wait until the Overview shows "Live" and every detector reads "warm" (about 10 s after start).
- **Tools.** Screen capture at 30 fps: Kap or QuickTime on macOS, Peek on Linux, ScreenToGif on Windows.
- **Export.** 960 px wide, 15 fps, under 8 MB:

  ```bash
  ffmpeg -i demo.mov -vf "fps=15,scale=960:-1:flags=lanczos,split[a][b];[a]palettegen[p];[b][p]paletteuse" docs/demo.gif
  ```

## Shots

| Time | Screen | Action | What the viewer should notice |
|---|---|---|---|
| 0–5 s | Overview | Hold still. | Six KPI cards updating live, and the revenue chart with its expected band. |
| 5–9 s | Settings | Press `g s`, then click **Trigger incident**. | One click injects an EU mobile payment failure. |
| 9–17 s | Overview | Press `g o` and wait. | Within about 7 s, cards turn red, anomaly markers appear and a "Critical incident" toast appears. |
| 17–27 s | Incident slide-over | Click **Investigate** on the toast. | The headline "Checkout errors are up …% vs expected. 9x% of the rise comes from region = EU, channel = mobile", then the timeline. |
| 27–35 s | Root cause | Click **Explain this incident**. | The breadcrumb All → region = EU → channel = mobile, the waterfall, and correlated signals (p95 latency, r ≈ +0.9). |
| 35–41 s | Summary card | Scroll to **Summary**. | The AI summary (or the template, with no key), and **Copy for Slack**. |
| 41–45 s | Incidents | Press `g i`, open the incident and click **Acknowledge**. | The incident is acknowledged with your name; end on the table. |

## Tips

- Keep the mouse still during the 7 s wait: the change should be on screen, not in the cursor.
- If the toast doesn't appear within 10 s, the history was still warming up. Restart and wait for "warm" before triggering.
- Don't record a real API key or Settings → API token on screen.
- Once `docs/demo.gif` exists, replace the README's hero screenshot with it. The screenshot stays as the GIF's fallback text link.
