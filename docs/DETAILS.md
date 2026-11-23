# EcoBridge: details

The deep detail behind the [README](../README.md): the commands, alerts
and buttons, install notes, settings, privacy and the protocol.

## The commands

Each command is answered by EcoBridge without the model, with the same
call to ecobot-mcp as ecobot's own buttons make (ecobot's
`lib/templates.py`, `CALLS`): `summary` of the command's readings, as a
chart, drawn by ecobot-mcp.

| Command | Key | ecobot-mcp call |
|---|---|---|
| `/status` | 📋 Status | `ecobot://status`: the gauges picture, with ecobot-mcp's report (the readings now, today's forecast, the pollen) |
| `/rain` | 🌧️ Rain | `summary {readings: ["rain"], period, chart: true}` |
| `/weather` | 🌦️ Weather | `… ["weather"]` (every reading, a panel each) |
| `/temperature` | 📈 Temperature | `… ["temperature"]` |
| `/humidity` | 💧 Humidity | `… ["humidity"]` |
| `/air_quality` | 🏭 Air Quality | `… ["air"]` |
| `/particulates` | 🔬 Particulates | `… ["pm2.5", "pm10", "pm1"]` |
| `/wind` | 💨 Wind | `… ["wind"]` |
| `/alerts` | 🔔 Alerts | this chat's alert settings |
| `/keyboard` | | shows (`/keyboard`) or hides (`/keyboard off`) the keyboard |

A chart command takes a period after it: `1d` (the default), `7d`, `1m`,
`3m` or `1y`, such as `/rain 7d`. Anything else gets "Try /rain, or
/rain 7d: a period of 1d, 7d, 1m, 3m or 1y." A chart is posted with its
title and ecobot-mcp's caption (the period and each reading's figures,
such as its high and low, or the rain total), as ecobot's bot sends it,
cut to fit a picture's caption on Telegram. A command that draws more
than two charts answers with the first two and posts the rest after
them, two to a post. When ecobot-mcp draws nothing, its own words are said ("There are
no rain readings for that period"); when it can't be reached, "Sorry, I
can't reach the weather service right now. Please try again in a
minute."

Calls ask for pictures (`chart_image: "png"`, `chart_points: "drawn"`, as
ecobot's bot does), so ecobot-mcp needs Pillow (`requirements-charts.txt`);
without it every chart says it couldn't be drawn.

### Questions and charts from the model

Typed questions need no addon: add ecobot-mcp to the MCP servers file as
an ordinary server, with `?charts=png` on its URL so its charts come as
pictures, beside the addon:

```jsonc
"ecobot": {
  "url": "http://127.0.0.1:8765/mcp?charts=png",
  "headers": {"Authorization": "Bearer ${ECO_TOKEN}"},
  "keywords": ["weather", "rain", "temperature", "humidity", "wind", "air", "pollen", "forecast", "uv"]
}
```

Irrigation-mcp works the same way. Don't give either a chat command named
as one of EcoBridge's.

## Alerts

EcoBridge reads ecobot-mcp's alert log, `ecobot://alerts?since=<the last
alert handled>`, every 30 seconds from when signalbot has connected
(so an alert is never posted before EcoBridge knows whether to give it
buttons), and `irrigation://alerts` the same way when
`ECO_IRRIGATION_MCP_URL` is set. Each new alert goes to the chats
subscribed to its type, oldest first:

- its text as ecobot-mcp wrote it ("🌧️ It's started raining: 0.4 mm so
  far"), with its link under it;
- its chart, when it has one (gusts, UV, temperature crossings,
  particulates): the chart's `drawn_by` replayed by ecobot-mcp, without
  fetching anything new, as ecobot does. A chart not drawn within 8
  seconds is left off;
- silently (Telegram's `disable_notification`) unless the chat turned the
  sound on for that type. Signal has no silent messages.

The last alert handled is kept with the log's identity, so a restart
neither repeats nor loses alerts, and alerts that expired meanwhile are
not sent (the morning's rain isn't news in the afternoon). At the first
start EcoBridge begins after the newest alert, except irrigation's, whose
unexpired alerts (a low battery, a pause) are still sent. A log replaced
while EcoBridge runs (ecobot-mcp on a new `alerts.sqlite`, its ids from 1
again) is noticed by its identity; EcoBridge goes on in it with the
alerts logged since it last read the old one through.

The types are those of ecobot-mcp's sources (read from `ecobot://station`
every 10 minutes; all of them until it has been read), and irrigation's
with `ECO_IRRIGATION_MCP_URL`:

| Type | `/alerts` word | Source |
|---|---|---|
| rain | `rain` | Ecowitt |
| gusts | `gusts`, `wind` | Ecowitt |
| UV | `uv` | Ecowitt |
| temperature crossing | `temps`, `temperature` | Ecowitt |
| particulates | `particulates` | AirGradient |
| pollen & asthma | `pollen_and_asthma`, `pollen`, `asthma` | Pollen |
| forecast changes | `forecast` | Forecast |
| irrigation battery | `irrigation_battery`, `battery` | irrigation-mcp |
| irrigation pause | `irrigation_pause`, `pause` | irrigation-mcp |

### `/alerts`

- `/alerts` shows this chat's settings: what is on, what is off, and
  which have sound.
- `/alerts on` and `/alerts off` set every type. On, a type added later
  comes on too; off, it stays off until turned on.
- `/alerts rain off`, `/alerts rain on` set one type. Turning off the last
  one is the same as `/alerts off`.
- `/alerts sound on`, `/alerts sound off` set the sound of every type;
  `/alerts rain sound on` of one.

A chat that never turned them on gets none: alerts are opt-in, as an
addon can't tell which chats want them. Anyone in an allowed chat may
change the settings: the addon can't see who a group's admins are.

The alerts reach a group only while the bot may post there: with
`announce`, a chat that has used one of EcoBridge's commands (such as
`/alerts on`) stays open to its posts with no expiry, within `chats`.
Without `announce`, only for 24 hours after its last command or press.

## Buttons, keyboard and refresh (Telegram)

The bot says in `initialize` whether its network shows buttons; only
Telegram's does. There:

- **Charts** (from a command or an alert) carry a button for each period
  ecobot-mcp says the chart is worth drawing over (`drawn_by.periods`:
  1D, 7D, 1M, 3M, 1Y for a chart of readings), the chart's own marked
  `• 7D`. A press redraws the chart over that period and edits the same
  message. A chart with no periods to offer has a 🔄.
- **🔄** under Status reads it again into the same message (the picture
  and the report); under an alert's chart it draws the chart again with
  the latest readings, the alert's text kept as it was.
- **🔔** under an alert opens that type's toggles: Alert (this chat gets
  the type or not) and, in a private chat while it is on, Sound. 🔔 ▾
  closes them.
- **`/alerts`** posts the settings with a toggle for each type, All on,
  All off, and in a private chat 🔊 Sound ▸, which shows the sound
  toggles of the types that are on.
- **The keyboard:** a private chat gets a persistent keyboard with its
  first command (and again when the keys change): Status, Rain, Weather,
  Temperature, Humidity, Air Quality, Particulates, Wind and Alerts. A
  tap sends its label, which the bot runs as the key's command (🌧️ Rain
  is `/rain`), so those commands must be in `chat_commands`.
  `/keyboard off` hides it, for good, until `/keyboard`.

A press is answered at once when its chart is ready within 8 seconds,
else with "Drawing 7D…" and the chart follows as soon as it is drawn. A
press under a chart EcoBridge no longer remembers (it keeps the newest
300 posts with buttons, across restarts) answers "That chart is out of
date, please ask again". signalbot itself remembers a post with buttons
for 30 days.

On Signal the buttons and the keyboard are left off, and the commands
carry everything: `/rain 7d`, `/alerts rain off`, `/alerts sound on`.

## How it runs

It is a separate program that signalbot starts as an
[MCP addon](https://github.com/robdevops/signalbot/blob/main/docs/FILES_LINKS_TOOLS_MCP.md#addons)
server. It speaks MCP 2025-06-18 over stdio (newline-delimited JSON-RPC),
with signalbot's addon extension, through signalbot's own Go package for
addons,
[`github.com/robdevops/signalbot/addon`](https://github.com/robdevops/signalbot/tree/main/addon).

It is also a client of ecobot-mcp: a minimal Streamable HTTP client
(`internal/ecomcp`), with nothing beyond Go's standard library. It sends
`initialize` (asking for revision 2025-06-18, which ecobot-mcp's SDK
serves to clients that read and poll rather than listen), keeps the
`Mcp-Session-Id` it is given, and sends `tools/call` and `resources/read`
with the bearer token, taking an answer as JSON or as a
`text/event-stream`. When ecobot-mcp restarts and forgets the session,
the next request makes another.

## Install notes

Build it with Go 1.27 or newer, as a static binary, which the Docker
image needs (it has no shell or runtimes) and systemd is happy with.

Give its full path as `command`. Under systemd there's nothing to mount:
the unit's `ProtectSystem=strict` leaves `/opt` readable. Under Docker,
mount the directory read-only at the same path, by adding
`- /opt/signalbot-addons:/opt/signalbot-addons:ro` to the volumes in
`compose.yaml`. In Docker, `127.0.0.1` is the container itself: set
`ECO_MCP_URL` to where the container reaches ecobot-mcp, and add that
host to ecobot-mcp's `MCP_ALLOWED_HOSTS`.

The server must be called `eco`: signalbot passes an addon the variables
that start with its server's name in capitals, then `_`, so `eco` gets
`ECO_TOKEN`, `ECO_MCP_URL` and the rest, and `ECO_STATE_DIR` is set for
it. EcoBridge needs `post` (its charts, alerts and edits), `announce`
(alerts days after a chat's last command) and, for private chats and
their keyboard, `dms`. It needs no `react`, `watch` or `model`.

`chat_commands` must give each command its tool of the same name with
`direct: true`. A chart can take ecobot-mcp a few seconds; a `timeout` of
30s leaves room for a slow one. The keyboard's keys run `/status`,
`/rain`, … `/alerts`, so keep those names.

An alert is one post a chat, and a press one edit, against the bot's
per-chat `rate` for the addon (by default 20 a minute, with a burst of 5).

### State directory and memory

EcoBridge keeps its files in `ECO_STATE_DIR`. signalbot sets it to
`addons/eco` in its own state directory (`/var/lib/signalbot/addons/eco`
under systemd, `/data/addons/eco` in Docker), and EcoBridge creates it,
for the bot's user alone. It shares the bot's memory limit, so allow for
`ECO_MEMLIMIT` in `mem_limit` or `MemoryMax`.

## Settings in full

| Variable | Default | Description |
|---|---|---|
| `ECO_MCP_URL` | `http://127.0.0.1:8765/mcp?charts=png` | ecobot-mcp's MCP endpoint, `http://` or `https://`. Never logged |
| `ECO_TOKEN` | empty | ecobot-mcp's bearer token, from `/var/lib/private/ecobot/auth_token` (or one of its `AUTH_TOKENS`); also sent to irrigation-mcp. Never logged |
| `ECO_IRRIGATION_MCP_URL` | empty | irrigation-mcp's endpoint (`http://127.0.0.1:8766/mcp`), for its alerts; empty for none |
| `ECO_STATE_DIR` | signalbot's `addons/eco` | Where EcoBridge keeps `eco.json` and its log. Created, mode 700, if missing; EcoBridge exits at start if it can't create, list and write it |
| `ECO_MEMLIMIT` | `64MiB` | Memory limit, applied with `debug.SetMemoryLimit`, written as `GOMEMLIMIT` is, at least `16MiB` |

## Privacy

EcoBridge gets only what signalbot's addon block allows: the text after
its commands, and each press's button, with the chat and the sender as
pseudonyms. It never sees a phone number, account ID, group ID or name.
Nothing reaches a model. It sends ecobot-mcp only the fixed calls above
and the reads of its resources; ecobot-mcp learns nothing of the chats.

### What it keeps

`$ECO_STATE_DIR/eco.json`, rewritten whole on each change:

- each chat's alert settings (by its pseudonym): the types on or off, the
  types with sound, whether it is a group, and the version of the
  keyboard a private chat was last sent;
- the last alert handled of each log, with the log's identity;
- the newest 300 posts with buttons: their chat, kind, text (a chart's
  title, Status's report, an alert's text, the settings), the call that
  draws their chart and, for an alert, its type;
- outbox ops the bot hasn't read yet, for at most an hour.

`$ECO_STATE_DIR/ecobridge.log` (moved to `ecobridge.log.1` past 4 MiB at
start) records commands and presses with their outcome, time and sizes,
and each alert's id, type and how many chats it reached. It never holds
message text, a reading, a report, a pseudonym, a URL or the token; for a
failure it says only its kind ("HTTP 401: the token isn't one it accepts
(ECO_TOKEN)", "JSON-RPC error -32602").

## The protocol

The `addon` package speaks the protocol. EcoBridge's tools are all for
the bot alone, so none is offered to the model:

- `status`, `rain`, `weather`, `temperature`, `humidity`, `air_quality`,
  `particulates`, `wind`, `alerts` and `keyboard` (`{args}`), the direct
  commands. Without buttons they answer with the chart (or Status, or the
  settings) itself. With buttons they answer nothing and queue a `post`
  with the picture and `buttons`, `onPress` `eco_press`; a private chat
  that hasn't the current keyboard first gets a `post` with `keyboard`.
  `/keyboard off` is a `post` with `removeKeyboard`.
- `eco_press` (`{press, post}`), the press of a button: it answers with
  the toast and queues an `edit` of `post` in its chat, with the new
  picture (if any), text and buttons.
- Alerts are `post`s with `silent` unless the chat turned the sound on,
  queued by EcoBridge's own poll of the alert logs; with buttons, they
  carry them as above.
