# Docker Setup Guide for WhatsApp MCP

This guide explains how to run the WhatsApp MCP server using Docker and Docker Compose.

## Architecture

The Docker setup consists of two separate containers:

1. **whatsapp-bridge**: A Go application that connects to WhatsApp Web API and provides a REST API
2. **mcp-server**: A Python application that implements the Model Context Protocol (MCP) for Claude

Both containers share a persistent volume for the SQLite database and session data.

## Prerequisites

- Docker Engine 20.10 or later
- Docker Compose 2.0 or later

## Quick Start

### 1. Build and Start the Services

```bash
# Build and start all services in detached mode
docker-compose up -d
```

### 2. First-Time Authentication

On first run, you'll need to authenticate with WhatsApp by scanning a QR code.

**Option 1: Web UI (Recommended)**

Open your browser and navigate to:
```
http://localhost:8085/auth-whatsapp
```

The page will automatically display the QR code and update when you're authenticated.

**Option 2: Terminal Logs**

```bash
# View the logs from the whatsapp-bridge to see the QR code
docker-compose logs -f whatsapp-bridge
```

Scan the QR code with your WhatsApp mobile app (WhatsApp > Settings > Linked Devices > Link a Device).

Once authenticated, the session will persist in the `whatsapp-store` volume, so you won't need to scan the QR code again unless you explicitly remove the volume.

### 3. Verify the Services are Running

```bash
# Check the status of all services
docker-compose ps

# View logs from both services
docker-compose logs -f
```

## Multi-Phone Setup

The docker-compose configuration supports multiple WhatsApp accounts simultaneously. By default, it includes:
- **Primary phone**: Accessible at `http://localhost:8085`
- **Berjan's phone**: Accessible at `http://localhost:8090`

### Managing Multiple Phones

Each phone has completely isolated:
- WhatsApp sessions (separate authentication)
- Message databases
- MCP server instances
- Docker volumes

### Starting Phones

```bash
# Start all phones
docker-compose up -d

# Start only the primary phone
docker-compose up -d whatsapp-bridge mcp-server

# Start only Berjan's phone
docker-compose up -d whatsapp-bridge-berjan mcp-server-berjan
```

### Authenticating Each Phone

Each phone must be authenticated separately:

**Primary Phone:**
```
http://localhost:8085/auth-whatsapp
```

**Berjan's Phone:**
```
http://localhost:8090/auth-whatsapp
```

Or view logs to scan QR codes:
```bash
# Primary phone
docker-compose logs -f whatsapp-bridge

# Berjan's phone
docker-compose logs -f whatsapp-bridge-berjan
```

### Managing Individual Phones

```bash
# Restart a specific phone
docker-compose restart whatsapp-bridge-berjan

# View logs for a specific phone
docker-compose logs -f whatsapp-bridge-berjan
docker-compose logs -f mcp-server-berjan

# Stop a specific phone
docker-compose stop whatsapp-bridge-berjan mcp-server-berjan
```

### Configuring Claude Desktop for Multiple Phones

Each phone requires its own MCP server configuration. To connect both phones to Claude Desktop, you need to run the MCP servers and configure them in your `claude_desktop_config.json`:

**Note:** The MCP servers run inside Docker containers with `stdin_open: true` and `tty: true`, which allows them to communicate via stdio. To connect Claude Desktop to them, you'll need to:

1. Use `docker-compose exec` to attach to the running MCP server container, or
2. Run the MCP servers directly on your host (outside Docker) and point them to the respective bridge APIs:
   - Primary: `http://localhost:8085/api`
   - Berjan: `http://localhost:8090/api`

Example host-based configuration for `claude_desktop_config.json`:
```json
{
  "mcpServers": {
    "whatsapp-primary": {
      "command": "/path/to/uv",
      "args": [
        "--directory",
        "/path/to/whatsapp-mcp/whatsapp-mcp-server",
        "run",
        "main.py"
      ],
      "env": {
        "WHATSAPP_API_BASE_URL": "http://localhost:8085/api",
        "MESSAGES_DB_PATH": "/path/to/whatsapp-store/messages.db"
      }
    },
    "whatsapp-berjan": {
      "command": "/path/to/uv",
      "args": [
        "--directory",
        "/path/to/whatsapp-mcp/whatsapp-mcp-server",
        "run",
        "main.py"
      ],
      "env": {
        "WHATSAPP_API_BASE_URL": "http://localhost:8090/api",
        "MESSAGES_DB_PATH": "/path/to/whatsapp-store-berjan/messages.db"
      }
    }
  }
}
```

### Adding More Phones

To add a third phone (e.g., "alice"), duplicate the berjan services in `docker-compose.yml` and adjust:
- Service names: `whatsapp-bridge-alice`, `mcp-server-alice`
- Port: `8092:8080` (or next available port)
- Volume: `whatsapp-store-alice`

## Common Operations

### View Logs

```bash
# View all logs
docker-compose logs -f

# View logs from specific service
docker-compose logs -f whatsapp-bridge
docker-compose logs -f mcp-server
```

### Restart Services

```bash
# Restart all services
docker-compose restart

# Restart specific service
docker-compose restart whatsapp-bridge
```

### Stop Services

```bash
# Stop all services (data persists in volume)
docker-compose down

# Stop and remove volumes (WARNING: This deletes your WhatsApp session and message history)
docker-compose down -v
```

### Rebuild After Code Changes

```bash
# Rebuild and restart services
docker-compose up -d --build

# Rebuild specific service
docker-compose build whatsapp-bridge
docker-compose up -d whatsapp-bridge
```

### Access the Bridge API

The WhatsApp Bridge REST API is accessible at:
- From host: `http://localhost:8080`
- From mcp-server container: `http://whatsapp-bridge:8080`

Test the API:
```bash
curl http://localhost:8080/api/send
```

## Data Persistence

All WhatsApp session data and message history is stored in the `whatsapp-store` Docker volume. This includes:

- WhatsApp session authentication (`whatsapp.db`)
- Message history (`messages.db`)
- Downloaded media files

To backup your data:
```bash
# Create a backup of the volume
docker run --rm -v whatsapp-store:/data -v $(pwd):/backup alpine tar czf /backup/whatsapp-backup.tar.gz -C /data .

# Restore from backup
docker run --rm -v whatsapp-store:/data -v $(pwd):/backup alpine tar xzf /backup/whatsapp-backup.tar.gz -C /data
```

To reset and start fresh:
```bash
# Use the reset script (recommended)
./reset.sh

# Or manually with docker-compose
docker-compose down -v
docker-compose up -d
```

## Configuration

### Environment Variables

You can customize the configuration by creating a `.env` file in the project root. See `.env.example` for available options.

```bash
# Copy the example file
cp .env.example .env

# Edit the configuration
nano .env
```

### Port Configuration

By default, the WhatsApp Bridge API is exposed on port 8080. To change this, edit `docker-compose.yml`:

```yaml
services:
  whatsapp-bridge:
    ports:
      - "8080:8080"  # Change the first number to use a different host port
```

## Troubleshooting

### QR Code Not Appearing

If the QR code doesn't appear in the logs:
1. Make sure the bridge container is running: `docker-compose ps`
2. Check for errors in the logs: `docker-compose logs whatsapp-bridge`
3. Restart the service: `docker-compose restart whatsapp-bridge`

### Container Exits Immediately

Check the logs for errors:
```bash
docker-compose logs whatsapp-bridge
docker-compose logs mcp-server
```

Common issues:
- Database file is locked (another instance is running)
- Insufficient permissions on the volume
- Network issues connecting to WhatsApp servers

### Re-authentication Required

WhatsApp may require re-authentication after about 20 days or if the session becomes invalid. Simply open the web UI or view the logs to scan the new QR code:

```bash
# Web UI (recommended)
# Open http://localhost:8085/auth-whatsapp in your browser

# Or view logs
docker-compose logs -f whatsapp-bridge
```

### Database Issues

If you encounter database corruption or sync issues:

```bash
# Use the reset script (recommended)
./reset.sh

# Or manually:
# Stop the services
docker-compose down

# Remove the volume (WARNING: Deletes all data)
docker volume rm whatsapp-store

# Start fresh
docker-compose up -d
```

### FFmpeg Not Working

If audio conversion fails, ensure FFmpeg is installed in the mcp-server container. Rebuild the image:

```bash
docker-compose build mcp-server
docker-compose up -d mcp-server
```

## Development

### Using Docker for Development

To develop with live code reloading, you can mount your source code as volumes:

```yaml
# Add to docker-compose.yml under the appropriate service
volumes:
  - ./whatsapp-bridge:/app:ro  # For Go bridge
  - ./whatsapp-mcp-server:/app  # For Python MCP
```

Note: For Go, you'll need to rebuild the binary after code changes.

### Accessing Container Shell

```bash
# Access the bridge container
docker-compose exec whatsapp-bridge sh

# Access the MCP server container
docker-compose exec mcp-server bash
```

## Security Considerations

1. **Network Exposure**: The bridge API is exposed on port 8080 by default. If running on a public server, consider using a firewall or reverse proxy with authentication.

2. **Volume Permissions**: The containers run as non-root users (UID 1000) for security. If you encounter permission issues, check the ownership of your volume.

3. **Secrets**: Never commit `.env` files with sensitive data to version control.

## Advanced Usage

### Running Without Docker Compose

If you prefer to use Docker commands directly:

```bash
# Create network
docker network create whatsapp-network

# Create volume
docker volume create whatsapp-store

# Run bridge
docker build -t whatsapp-bridge ./whatsapp-bridge
docker run -d --name whatsapp-bridge \
  --network whatsapp-network \
  -p 8080:8080 \
  -v whatsapp-store:/app/store \
  whatsapp-bridge

# Run MCP server
docker build -t mcp-server ./whatsapp-mcp-server
docker run -d --name mcp-server \
  --network whatsapp-network \
  -v whatsapp-store:/app/store:ro \
  -e WHATSAPP_API_BASE_URL=http://whatsapp-bridge:8080/api \
  -e MESSAGES_DB_PATH=/app/store/messages.db \
  mcp-server
```

### Health Checks

The bridge container includes a health check. You can view the health status:

```bash
docker-compose ps
# or
docker inspect whatsapp-bridge --format='{{.State.Health.Status}}'
```

## Support

For issues and questions:
- Check the main [README.md](README.md) for general usage
- Review the [GitHub issues](https://github.com/lharries/whatsapp-mcp/issues)
- Check Docker logs for error messages
