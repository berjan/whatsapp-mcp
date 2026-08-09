#!/bin/bash

# WhatsApp History Sync Script
# This script triggers the WhatsApp bridge to request message history from WhatsApp servers

echo "🔄 Requesting WhatsApp message history sync..."
echo ""

# Make the API call
RESPONSE=$(curl -s -X POST http://localhost:8085/api/sync-history)

# Check if curl succeeded
if [ $? -ne 0 ]; then
    echo "❌ Error: Failed to connect to WhatsApp bridge (is it running?)"
    exit 1
fi

# Parse the response
SUCCESS=$(echo "$RESPONSE" | grep -o '"success":[^,}]*' | cut -d':' -f2)
MESSAGE=$(echo "$RESPONSE" | grep -o '"message":"[^"]*"' | cut -d'"' -f4)

if [ "$SUCCESS" = "true" ]; then
    echo "✅ History sync requested successfully!"
    echo ""
    echo "📥 WhatsApp will now send message history in the background."
    echo "   This may take a few moments depending on message count."
    echo ""
    echo "💡 Tips:"
    echo "   - Check logs: docker-compose logs -f whatsapp-bridge"
    echo "   - Look for: 'History sync' and 'Stored message' entries"
    echo "   - Re-run this script if needed to fetch more history"
    echo ""
else
    echo "❌ Failed to request history sync"
    echo "   Reason: $MESSAGE"
    exit 1
fi
