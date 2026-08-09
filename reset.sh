#!/bin/bash

# WhatsApp MCP Database Reset Script
# This script performs a full reset of the WhatsApp bridge,
# removing all authentication and message data.

set -e

echo "========================================="
echo "WhatsApp MCP Database Reset"
echo "========================================="
echo ""
echo "WARNING: This will delete:"
echo "  - WhatsApp authentication (whatsapp.db)"
echo "  - All message history (messages.db)"
echo "  - All downloaded media files"
echo ""
read -p "Are you sure you want to continue? (y/N): " -n 1 -r
echo ""

if [[ ! $REPLY =~ ^[Yy]$ ]]; then
    echo "Reset cancelled."
    exit 0
fi

echo ""
echo "Starting reset process..."
echo ""

# Step 1: Stop whatsapp-bridge only
echo "[1/6] Stopping WhatsApp bridge..."
docker-compose stop whatsapp-bridge

# Step 2: Remove whatsapp-bridge container
echo "[2/6] Removing WhatsApp bridge container..."
docker-compose rm -f whatsapp-bridge

# Step 3: Remove the volume
echo "[3/6] Removing whatsapp-store volume..."
docker volume rm whatsapp-store 2>/dev/null || echo "Volume already removed or doesn't exist"

# Step 4: Rebuild whatsapp-bridge image
echo "[4/6] Rebuilding WhatsApp bridge image..."
docker-compose build whatsapp-bridge

# Step 5: Start whatsapp-bridge only
echo "[5/6] Starting WhatsApp bridge..."
docker-compose up -d whatsapp-bridge

# Wait a moment for containers to start
sleep 3

# Step 6: Show authentication instructions
echo "[6/6] Ready to authenticate!"
echo ""
echo "========================================="
echo "To authenticate, choose one option:"
echo "========================================="
echo ""
echo "Option 1 (Recommended): Open your browser to:"
echo "  http://localhost:8085/auth-whatsapp"
echo ""
echo "Option 2: View QR code in logs (press Ctrl+C to exit)"
echo "  Following logs below..."
echo ""
echo "========================================="
echo ""

# Give user time to read the message
sleep 2

docker-compose logs -f whatsapp-bridge
