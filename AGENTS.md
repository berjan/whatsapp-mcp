# AGENTS.md — WhatsApp MCP / Bridge

Guide for AI agents working on this project or consuming its APIs.

## What this project is

A **WhatsApp Web bridge** (Go) that stores messages in SQLite and exposes a **REST API** for reading and searching them. An optional Python MCP server exists but is **not used in production** — agents should use **REST calls only**.

Primary use case: give agents scoped access to **Island Bookings (IB) work WhatsApp groups** without searching personal chats.

## Where things live

| Location | Role |
|----------|------|
| **GitHub** `git@github.com:berjan/whatsapp-mcp.git` | Source of truth |
| **Local dev** `/home/berjan/comms/whatsapp-mcp` | Clone for editing, commit, push |
| **Production** `ai turbo` — `/srv/whatsapp-mcp` | Running Docker stack |
| **Public URL** | https://whatsapp-berjan.dev.bruens.it (nginx on i9 office, dev-site auth required) |

### Architecture

```
WhatsApp Web  ↔  whatsapp-bridge (Go, port 8090)  ↔  SQLite (messages.db)
                         │
              config/work-groups.yaml (IB group mapping)
                         │
              nginx → whatsapp-berjan.dev.bruens.it
```

Two bridge instances exist on ai turbo:

| Instance | Container | Port | Public URL | Work groups |
|----------|-----------|------|------------|-------------|
| Default | `whatsapp-bridge` | 8085 | https://whatsapp.dev.bruens.it | No |
| Berjan | `whatsapp-bridge-berjan` | 8090 | https://whatsapp-berjan.dev.bruens.it | **Yes** |

**Always use the Berjan instance** for IB work-group endpoints.

## Deploy workflow

1. Edit code in local clone (`/home/berjan/comms/whatsapp-mcp`)
2. Commit and push to GitHub
3. Sync to server and rebuild:

```bash
rsync -av --exclude '.git' --exclude 'whatsmeow' /home/berjan/comms/whatsapp-mcp/ root@192.168.1.75:/srv/whatsapp-mcp/
ssh root@192.168.1.75 'cd /srv/whatsapp-mcp && docker compose build whatsapp-bridge-berjan && docker compose up -d --force-recreate whatsapp-bridge-berjan'
```

After changing `config/work-groups.yaml`, recreate the Berjan container so the bind mount picks up the file:

```bash
ssh root@192.168.1.75 'cd /srv/whatsapp-mcp && docker compose up -d --force-recreate whatsapp-bridge-berjan'
```

## Authentication

Check status:

```http
GET /api/auth-whatsapp/status
```

Re-authenticate (human required — scan QR):

https://whatsapp-berjan.dev.bruens.it/auth-whatsapp

If the bridge shows "Connection error" or `has_qr_code: false` while logged out, check container logs. Common fixes: update whatsmeow, recreate container, scan QR again.

## Work-group REST API (primary interface for agents)

Base URL: `https://whatsapp-berjan.dev.bruens.it` (or `http://192.168.1.75:8090` from the server)

Config: `config/work-groups.yaml` — defines profiles and groups. Mounted into `whatsapp-bridge-berjan` only.

### Endpoints

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/work/profiles` | List profiles (e.g. `ib`) |
| GET | `/api/work/ib/groups` | Configured groups + JID + message counts + status |
| GET | `/api/work/ib/messages` | Messages across **all** IB groups |
| GET | `/api/work/ib/groups/{slug}/messages` | Messages for one group |
| GET | `/api/work/ib/search?q=...` | Full-text search within IB groups (`q` required) |

Shared query params: `limit`, `page`, `since`, `before`, `q`

### IB groups (profile `ib`)

| Slug | WhatsApp name | Notes |
|------|---------------|-------|
| `work-ib` | Work IB | General IB team chat |
| `seudamgo-api` | Seudamgo - API | Ferry operator API integration |
| `portal-questions` | Island Bookings portal questions | Trailing space in WA name — use slug or JID |
| `calendar-api` | Calender API getaway | Typo "Calender" in WA name — use slug or JID |
| `bw-gili-api` | BW Gili Bookings API | Ferry operator API integration |
| `awm-viaferry` | AWM x Viaferry | |

Group status values: `ok`, `not_found`, `no_messages`, `error`.

### Example agent queries

```http
GET /api/work/ib/groups
GET /api/work/ib/messages?limit=50&since=2026-07-01
GET /api/work/ib/groups/seudamgo-api/messages?q=viaferry&limit=20
GET /api/work/ib/search?q=api+account&limit=10
```

### General message API (non-scoped)

```http
GET /api/messages?chat_jid=...&limit=50&q=searchterm
GET /api/contacts
GET /api/message?message_id=...&chat_jid=...
GET /api/profile-picture?phone=+31612345678   # or jid=; preview=1, existing_id=
```

## Key source files

| File | Purpose |
|------|---------|
| `whatsapp-bridge/main.go` | REST API, auth UI, message storage |
| `whatsapp-bridge/work_groups.go` | Work-group config loading + `/api/work/*` handlers |
| `config/work-groups.yaml` | IB group definitions (slugs, names, optional JIDs) |
| `docker-compose.yml` | Multi-instance Docker setup |

When adding REST endpoints, also update the hardcoded discovery list in `main.go` (~line 1240).

## Adding or fixing groups

1. Find exact WhatsApp group name or JID (names may have typos or trailing spaces)
2. Edit `config/work-groups.yaml` — prefer explicit `jid:` over name matching
3. Recreate `whatsapp-bridge-berjan` container
4. Verify: `GET /api/work/ib/groups`

To discover group names from the server:

```bash
ssh root@192.168.1.75 'curl -s http://127.0.0.1:8090/api/work/ib/groups'
```

## Important constraints

- **REST only** — do not depend on MCP containers (`whatsapp-mcp-server-berjan` is not required)
- **Read-only for agents** — search and read messages; sending uses `POST /api/send` (use with care)
- **Historical data** — messages come from SQLite; new messages require an authenticated bridge
- **Secrets in messages** — group chats may contain API keys and credentials; handle appropriately
- **No natural-language API** — agents must call search/list endpoints and interpret JSON results

## SSH access

From `~/.ssh/config`:

```
Host ai turbo
    HostName 192.168.1.75
    User root
```

Production path: `/srv/whatsapp-mcp`
