# Hercules

A small, self-hostable telemetry backend — a [Anvil](../anvil) clone. It ingests
device telemetry sent via the **Pouch** uplink (relayed by **CDG**), stores it as
timeseries in SQLite, shows it in the browser (recent-readings table + one
graph), and serves the **downlink** that CDG polls.

**Stack:** Go (stdlib `net/http`) + pure-Go SQLite (`modernc.org/sqlite`, no
cgo) → a single static binary, trivial to deploy on fly.io.

## Endpoints

| Endpoint | Caller | Purpose |
|---|---|---|
| `POST /.s/sensor` | device → CDG | uplink; JSON `{"temp":<n>}`, device id in `Cdg-Source` header → stored, returns `201` |
| `GET /read` | CDG | downlink poll; returns `multipart/mixed`, one part per downlink (`Path:`, `Content-Type:`, payload) |
| `POST /.c/status`, `POST /.u/c/main` | device → CDG | settings/OTA uplinks; accepted, return `200`, not processed (v1) |
| `GET /` | browser | UI: table + chart + "Set Downlink" control |
| `GET /api/readings?limit=&metric=&device=` | UI | readings JSON, newest first |
| `GET /api/downlink` / `POST /api/downlink` | UI | read / set the current downlink |
| `POST /telemetry` | manual/test | JSON `{"device_id","temperature"}` ingest (device does **not** use this) |

## Run locally

```bash
cd hercules
go build -o hercules .
PORT=8088 HERCULES_DB=hercules.db ./hercules
# → http://localhost:8088
```

`PORT` defaults to `8088`, which matches `_cdg_run/cdg.yaml` — so the local
end-to-end loop needs **no cdg.yaml edits**.

### Smoke test without a device

```bash
# uplink (simulates what CDG relays from the device)
curl -X POST localhost:8088/.s/sensor -H 'Cdg-Source: demo-device' -d '{"temp":23.5}'

# set a downlink (what the UI does)
curl -X POST localhost:8088/api/downlink -H 'Content-Type: application/json' \
  -d '{"payload":"{\"led\":\"on\"}","path":"/echo","content_type":"application/json"}'

# downlink read (what CDG polls)
curl -i localhost:8088/read -H 'Cdg-Source: demo-device'
```

Open <http://localhost:8088> — the reading appears in the table and graph
(auto-refresh every 2s); use **Set Downlink** to change the payload.

## End-to-end with CDG

`_cdg_run/cdg.yaml` already points both backend fields at `http://localhost:8088`:

- `service.sockets[id=svc-http].parameters.destination` → uplink base URL
- `device.sockets[id=svc-pouch].parameters.services[].address` → `…/read`

So with Hercules on `:8088`, just run CDG (`_cdg_run/cdg`) and drive a device —
or `marsupial` (the CDG CLI Pouch client in `_cdg_run/`) — and watch readings
land in the UI while the device receives whatever downlink you set. To target a
different host/port (e.g. a fly.io deploy), change those two values in
`cdg.yaml` (swap the host, keep `/read` on the downlink address).

## Deploy to fly.io

```bash
fly launch --no-deploy            # or edit app name in fly.toml
fly volumes create hercules_data --size 1 --region ord
fly deploy
```

The container runs on `PORT=8080` with the SQLite DB on the mounted volume at
`/data/hercules.db` (see `fly.toml`). Keep a **single** machine so one SQLite
file stays authoritative.

## Storage

SQLite, two tables (`readings`, `downlink`) — schema and the rationale for how
it's generalized (second metric/device, OTA-style staged rollouts without
changing the `/read` wire format) are in [`ARCHITECTURE.md`](./ARCHITECTURE.md)
§5.1.
