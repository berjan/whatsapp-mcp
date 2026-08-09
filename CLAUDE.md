# Claude Development Notes

This document contains important architectural notes, design decisions, and development guidelines for the WhatsApp MCP project.

## Project Overview

This project consists of two main components:

1. **whatsapp-bridge** (Go) - WhatsApp Web API bridge using whatsmeow
2. **whatsapp-mcp-server** (Python) - MCP (Model Context Protocol) server that exposes WhatsApp functionality to Claude

## Architecture

### Docker Compose Setup

The system supports multiple WhatsApp instances:
- Each instance has its own bridge and MCP server
- Persistent storage via Docker volumes for session and message data
- Health checks ensure bridge is ready before MCP server starts

### Data Flow

```
WhatsApp Web <-> whatsapp-bridge (Go) <-> REST API <-> mcp-server (Python) <-> Claude
                        |
                    SQLite DBs
                    (messages.db, whatsapp.db)
```

## API Endpoints

### Discovery Endpoint: `/api`

**⚠️ IMPORTANT: NOT DYNAMIC**

The API discovery endpoint (`GET /api`) returns a list of all available endpoints with their documentation. However, this list is **hardcoded** in `main.go` at line ~1226.

**Implications:**
- When adding new endpoints, you MUST manually update the discovery endpoint
- When changing parameters, update the documentation in the discovery endpoint
- The endpoint list will become stale if not maintained

**Location:** `whatsapp-bridge/main.go:1226` in the `startRESTServer()` function

**Future Enhancement:**
Consider implementing a registry system where endpoints self-register upon creation. This would ensure the discovery endpoint stays synchronized automatically.

### Media Serving Endpoint: `/api/media/{chat_jid}/{filename}`

Added to serve downloaded media files via HTTP. Includes:
- Path traversal protection
- MIME type detection
- Proper HTTP headers
- 404 handling for non-existent files

**Security:** Only serves files from the `store/` directory with validation to prevent directory traversal attacks.

## Development Guidelines

### Adding New API Endpoints

When adding a new endpoint to `whatsapp-bridge/main.go`:

1. Implement the handler function
2. Register it with `http.HandleFunc()`
3. **⚠️ UPDATE THE DISCOVERY ENDPOINT** at line ~1226
4. Add the endpoint to the `endpoints` array with:
   - `path`: The URL path
   - `method`: HTTP method (GET, POST, etc.)
   - `description`: Clear description of functionality
   - `parameters`: Map of parameter names to descriptions

### Building and Deploying

```bash
# Rebuild a specific service
docker-compose build --no-cache whatsapp-bridge-berjan

# Restart with new image
docker-compose up -d whatsapp-bridge-berjan

# View logs
docker-compose logs -f whatsapp-bridge-berjan
```

**Note:** Docker may cache builds. Use `--no-cache` when code changes aren't being picked up.

## Database Schema

### messages.db

Stores WhatsApp messages with media metadata:
- `id`: Message ID
- `chat_jid`: Chat identifier
- `sender`: Sender JID
- `content`: Message text
- `timestamp`: Message time
- `is_from_me`: Boolean
- `media_type`: Type of media (image, video, audio, document)
- `filename`: Original filename
- `url`: WhatsApp media URL
- `media_key`: Encryption key (BLOB)
- `file_sha256`, `file_enc_sha256`: File hashes
- `file_length`: File size

### Media Storage

Downloaded media is stored at:
```
store/{chat_jid}/{filename}
```

Files are downloaded on-demand via `/api/download` and then served via `/api/media/`.

## Known Limitations

1. **Discovery endpoint is not dynamic** - Requires manual updates
2. **No OpenAPI/Swagger spec** - API documentation only via discovery endpoint
3. **Media must be downloaded before serving** - No direct streaming from WhatsApp
4. **Single-threaded Go server** - May need connection pooling for high load

## Testing Endpoints

```bash
# Get API documentation
curl http://localhost:8090/api | jq .

# List messages from a chat
curl "http://localhost:8090/api/messages?chat_jid=123@s.whatsapp.net&limit=10" | jq .

# Download media
curl -X POST http://localhost:8090/api/download \
  -H "Content-Type: application/json" \
  -d '{"message_id": "ABC123", "chat_jid": "123@s.whatsapp.net"}' | jq .

# Serve media
curl "http://localhost:8090/api/media/123@s.whatsapp.net/image.jpg" -o image.jpg
```

## Recent Changes

### 2026-01-29
- Added `/api/media/` endpoint for serving downloaded media files
- Added `/api` discovery endpoint (hardcoded)
- Enhanced `/api/download` response to include `media_url` field
- Added proper MIME type detection for media files
- Implemented security measures for path traversal prevention

## Future Improvements

1. **Dynamic endpoint registration system**
2. **OpenAPI/Swagger specification generation**
3. **Streaming media directly from WhatsApp** (bypass download step)
4. **Rate limiting and authentication**
5. **WebSocket support for real-time messages**
6. **Automatic media cleanup** (old files)
7. **Better error handling and logging**
8. **Unit and integration tests**

---

Last updated: 2026-01-29
