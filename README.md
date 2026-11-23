# EcoBridge

[ecobot](https://github.com/robdevops/ecobot)'s chat features for
[signalbot](https://github.com/robdevops/signalbot), so one bot serves
both Signal and Telegram. ecobot-mcp keeps the readings, the alert rules
and the charts; EcoBridge is its client, an addon of signalbot's.

```
/status              the station's gauges and the report
/rain                the rain chart of the last day
/rain 7d             … of the last week (1d, 7d, 1m, 3m or 1y)
/weather /temperature /humidity /air_quality /particulates /wind
/alerts              this chat's alert settings
/alerts on | off     every alert type on or off
/alerts rain off     one type on or off
/alerts sound on     alerts make a sound (they are silent until then)
/keyboard off        hide the buttons in a private Telegram chat
```

The commands answer at once, without the model. Typed questions ("will it
rain tomorrow?") are the model's: add ecobot-mcp to the MCP servers file
as an ordinary server too (see [docs/DETAILS.md](docs/DETAILS.md#questions-and-charts-from-the-model)).

## Alerts

A chat gets ecobot-mcp's alerts (rain, gusts, UV, temperature crossings,
particulates, pollen and asthma, forecast changes, and irrigation-mcp's if
set) once it turns them on with `/alerts on`, until `/alerts off`. Each
comes with its chart when it has one. Alerts are silent unless the chat
turns the sound on (Telegram: no notification sound; Signal has no silent
messages). Anyone in an allowed chat may change the settings.

## On Telegram

- Charts carry **1D 7D 1M 3M 1Y** buttons that redraw them in place, and
  Status a 🔄 that reads it again.
- Alerts carry 🔔, which opens the toggles for that alert type, and a 🔄
  under their chart.
- A private chat gets a keyboard under the message box: Status, Rain,
  Weather, Temperature, Humidity, Air Quality, Particulates, Wind and
  Alerts.

Signal has no buttons: there the commands do the same (`/rain 7d`,
`/alerts rain off`).

## Quick start

You need ecobot-mcp running, signalbot with the addon protocol's
`announce`, `silent`, buttons, keyboard and `edit` additions, and Go 1.27
or newer.

1. **Build it:**

   ```
   git clone https://github.com/robdevops/ecobridge.git
   cd ecobridge
   CGO_ENABLED=0 go build -ldflags='-s -w' -o /tmp/ecobridge . && sudo install -D -m 755 /tmp/ecobridge /opt/signalbot-addons/ecobridge
   ```

2. **Give it ecobot-mcp's token.** Copy it from
   `/var/lib/private/ecobot/auth_token` into signalbot's environment file
   (`/etc/signalbot.env`):

   ```
   ECO_TOKEN=…
   ```

   ecobot-mcp is reached at `http://127.0.0.1:8765/mcp?charts=png` unless
   `ECO_MCP_URL` says otherwise.

3. **Add it to the MCP servers file** (`MCP_CONFIG`). It must be called
   `eco`: signalbot passes an addon server the variables that start with
   its name in capitals and `_`, so `eco` gets `ECO_TOKEN` and the rest.
   `announce` keeps a chat open to alerts days after it last used a
   command; `dms` is for private chats (and their keyboard).

   ```json
   {"mcpServers": {
     "eco": {
       "command": "/opt/signalbot-addons/ecobridge",
       "chat_commands": {
         "status": {"tool": "status", "direct": true, "timeout": "30s"},
         "rain": {"tool": "rain", "direct": true, "timeout": "30s"},
         "weather": {"tool": "weather", "direct": true, "timeout": "30s"},
         "temperature": {"tool": "temperature", "direct": true, "timeout": "30s"},
         "humidity": {"tool": "humidity", "direct": true, "timeout": "30s"},
         "air_quality": {"tool": "air_quality", "direct": true, "timeout": "30s"},
         "particulates": {"tool": "particulates", "direct": true, "timeout": "30s"},
         "wind": {"tool": "wind", "direct": true, "timeout": "30s"},
         "alerts": {"tool": "alerts", "direct": true},
         "keyboard": {"tool": "keyboard", "direct": true}
       },
       "addon": {"chats": ["all"], "dms": true, "post": true, "announce": true}
     }
   }}
   ```

   If the file already has servers, add the `"eco": {...}` entry to its
   `mcpServers` beside them.

4. **Restart signalbot**, then send `/status`, and `/alerts on` where you
   want the alerts.

All the settings, the buttons in detail, and the Docker and systemd notes
are in [docs/DETAILS.md](docs/DETAILS.md).

## Privacy

Commands and presses never reach a model. EcoBridge keeps each chat's
alert settings, the last alert handled, and what its last 300 charts
show (for their buttons). Its log never holds message text, a reading,
a URL or the token.

More: [docs/DETAILS.md](docs/DETAILS.md)
