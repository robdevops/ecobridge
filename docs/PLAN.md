# Plan: EcoBridge, an ecobot addon for signalbot

## Context

ecobot (github.com/robdevops/ecobot) has two parts:

- **ecobot-mcp:** sources, storage, alert rules and chart drawing. It's served over MCP at `:8765/mcp`.
- **A thin Telegram bot.**

EcoBridge brings that bot's features to signalbot as an addon, like GeoGuess, TriviaQuiz and SongGuess, giving one bot for both Signal and Telegram. ecobot-mcp is unchanged; EcoBridge is its client. It lives in a new repo.

**Kept:**

- **Instant commands:** `/status`, `/rain`, `/weather`, `/temperature`, `/humidity`, `/air_quality`, `/particulates`, `/wind`.
- **Alerts**, with per-chat `/alerts` settings.
- **Silent alerts.**
- **Telegram buttons:**
  - period buttons under a chart (1D, 7D, 1M, 3M, 1Y), redrawing it in place;
  - 🔄 under Status and alert charts, re-reading them into the same message;
  - 🔔 toggles under each alert.
- **The keyboard:** a persistent button keyboard in Telegram private chats (Status, Rain, Weather, Temperature, Humidity, Air Quality, Particulates, Wind, Alerts).
- **Signal fallback:** Signal has no buttons, so there the same things are the commands (`/rain 7d`, `/status`, `/alerts rain off`).

**Dropped:**

- prompts as commands;
- per-question reasoning effort.

**Needs no addon.** Typed questions and charts already work once ecobot-mcp is added to `MCP_CONFIG` as an ordinary MCP server, with `?charts=png` on its URL. Irrigation-mcp works the same way.

## The addon

It's a new Go repo, built like the games: the `github.com/robdevops/signalbot/addon` package, stdio, direct commands and the outbox.

### Settings

| Variable | What it is |
|---|---|
| `ECO_MCP_URL` | Default `http://127.0.0.1:8765/mcp?charts=png`. |
| `ECO_TOKEN` | ecobot-mcp's bearer token, copied from `/var/lib/private/ecobot/auth_token` into `/etc/signalbot.env`. |
| `ECO_IRRIGATION_MCP_URL` | Optional, for irrigation alerts. |
| `ECO_STATE_DIR` | Set automatically, as for the games. |

### Talking to ecobot-mcp

A minimal streamable-HTTP JSON-RPC client:

- **Calls:** `initialize` (keeping the `Mcp-Session-Id`), `tools/call` and `resources/read`.
- **Answers:** handles both JSON and `text/event-stream` responses.
- **Dependencies:** no new ones.

### Instant commands

These are direct tools, answered without the model:

- **Charts:** each command makes the same ecobot-mcp call as ecobot's buttons do (`lib/templates.py`, CALLS).
- **`/status`:** the gauges picture plus the `ecobot://status` report (see `lib/status.py` and `lib/bot.py`).
- **Period:** an optional argument, e.g. `/rain 7d`. Accepted values are 1d, 7d, 1m, 3m and 1y.

### Alerts

- **Polling:** read `ecobot://alerts`, and `irrigation://alerts` if set, every 30s.
- **Last id:** keep the last id handled in the state dir, so a restart neither repeats nor loses alerts.
- **Posting:** post each new alert with its chart, if it has one (`lib/alerts/pictures.py` CHARTS, `lib/alerts/kinds.py`), to the chats subscribed to that kind.
- **Silent:** alerts are silent unless the chat has turned sound on.

### `/alerts` settings

- **Commands:**
  - `/alerts` shows this chat's settings;
  - `/alerts on` or `/alerts off` sets all types at once;
  - `/alerts rain off` sets one type;
  - `/alerts sound on` or `/alerts sound off` sets the sound.
- **Storage:** settings are kept per chat in the state dir.
- **Who can change them:** anyone in an allowed chat. The addon can't see who the group admins are.

### Buttons, keyboard and refresh (Telegram)

- **Period buttons:** a chart posted by a command or alert carries 1D/7D/1M/3M/1Y buttons. A press redraws the chart for that period and edits the same message.
- **🔄:** under `/status` and alert charts. A press re-reads the readings and edits the message, keeping an alert's text as it was.
- **🔔 under alerts:** opens the chat's toggles for that alert type, plus sound in private chats.
- **Keyboard:** private chats get a persistent keyboard; a tap sends its label, which EcoBridge answers as the matching command. `/keyboard off` hides it.
- **Charts kept:** the question behind each of the last 300 charts is kept in the state dir, so buttons keep working across restarts. An older chart answers "out of date, ask again".

### Example MCP JSON

- **Commands:** the `chat_commands`, each with `direct`.
- **Addon block:** `{"chats": ["all"], "post": true, "announce": true}`.

### Docs

- **README:** a light read, with a quick start covering `ECO_TOKEN`, the commands and the alerts.
- **`docs/DETAILS.md`:** everything else.

### Tests

- a fake ecobot-mcp (`httptest`) that answers in JSON and SSE;
- the commands;
- alerts reaching subscribed chats only;
- the last id surviving a restart;
- silent vs sound;
- parsing of the settings;
- a period button press editing its chart, and 🔄 re-reading it;
- a keyboard tap answered as its command.

## What the addon needs from the addon protocol

Five additions to signalbot, in one PR.

1. **Posting days later.**
   - **Today:** an addon can only post in a chat within 24h of that chat last using its commands (`leaseLife` in `internal/features/mcp/watch.go`). Alerts can come days later.
   - **Change:** a new addon block setting, `"announce": true`. A chat that has used one of the addon's commands (e.g. `/alerts on`) stays open to its posts with no expiry, within `chats`.
   - **Restarts:** leases already survive restarts.
2. **Silent posts.**
   - **Change:** a new `silent` flag on a post op.
   - **Telegram:** sends with `disable_notification`.
   - **Signal:** has no silent send, so the flag is ignored there.
   - **Also update:** the schema, docs and tests.

3. **Buttons and presses.**
   - **Buttons:** a post op may carry `buttons`, rows of `{label, data}` (at most 5×5; label ≤ 32 runes; data ≤ 64 bytes, Telegram's limit), and `onPress`, the name of one of the addon's bot-only tools. Telegram shows them as an inline keyboard; Signal leaves them off.
   - **Presses:** a press calls `onPress` with `{"press": data, "post": <the post's op ID>}` and the presser's context (chat, sender). It needs no watch, so buttons under a days-old alert still work. The tool's result text, if any, is shown as Telegram's toast.
   - **Memory:** signalbot remembers which addon post each Telegram message is, along with its `onPress`, for 30 days (the newest 1,000 per addon), across restarts.
   - **Capability:** the bot says in `initialize` whether it can show buttons (`buttons`), true only on Telegram.
4. **Keyboard.**
   - A post op may carry `keyboard`, rows of `{label, command}`, shown in a Telegram private chat as the persistent reply keyboard, or `removeKeyboard: true`.
   - signalbot remembers each chat's keyboard. A message exactly equal to one of its labels is handled as that command (e.g. "🌧 Rain" as `/rain`). That runs the addon's direct command, so it needs no watch.
5. **Editing a post.**
   - A new `edit` op names an earlier post of the addon's by op ID (`post` and `chat`, like the reaction target) and replaces its text, picture and buttons.
   - **Telegram:** `editMessageMedia` (picture), `editMessageCaption` or `editMessageText`, plus `editMessageReplyMarkup`.
   - **Signal:** a text edit if there's no picture; otherwise the new picture is sent as a new message.
   - **Rules:** the same as posts (permission, rate, lease). It works on posts remembered as in point 3.

Additions 3–5 are the biggest part: new protocol fields, Telegram callback queries, keyboards, and message edits in both adapters.

Without addition 1, alerts only reach chats that used a command in the last day. Without addition 2, alerts aren't silent. Without 3–5, Telegram has no buttons, keyboard or refresh; the commands still work.

## Order

1. Make the two protocol additions, run signalbot's CI, and push them with a PR.
2. Build EcoBridge, pinned to that signalbot commit.

## Verification

- **signalbot:** the full CI set, including gofmt, vet, the race tests, the tag builds, the build that must fail, and `go.mod` unchanged.
- **EcoBridge:** gofmt, vet and `go test -race`.
- **Live check, after deploying:**
  - `/status` gives the gauges and the report with no model;
  - `/rain 7d` gives a chart;
  - after `/alerts on`, an alert arrives, silently on Telegram;
  - after `/alerts off`, it doesn't;
  - on Telegram, a period button redraws the chart in place, and the keyboard's Rain button gives the rain chart.
