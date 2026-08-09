FROM python:3.11-slim

# Install system dependencies including FFmpeg for audio conversion
RUN apt-get update && apt-get install -y \
    ffmpeg \
    curl \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

# Install UV package manager
RUN curl -LsSf https://astral.sh/uv/install.sh | sh
ENV PATH="/root/.local/bin:$PATH"

# Create app user for security
RUN groupadd -g 1000 appuser && \
    useradd -r -u 1000 -g appuser appuser

# Set working directory
WORKDIR /app

# Copy dependency files first for better caching
COPY pyproject.toml uv.lock ./

# Install Python dependencies using UV
RUN uv sync --frozen

# Copy source code
COPY . .

# Set permissions and make UV accessible to appuser
RUN chown -R appuser:appuser /app && \
    mkdir -p /home/appuser/.local/bin && \
    cp /root/.local/bin/uv /home/appuser/.local/bin/ && \
    cp /root/.local/bin/uvx /home/appuser/.local/bin/ && \
    chown -R appuser:appuser /home/appuser/.local

# Switch to non-root user
USER appuser

# Set environment variables
ENV PATH="/home/appuser/.local/bin:$PATH"
ENV WHATSAPP_API_BASE_URL=http://whatsapp-bridge:8080/api
ENV MESSAGES_DB_PATH=/app/store/messages.db
ENV PYTHONUNBUFFERED=1

# Run the MCP server
CMD ["uv", "run", "main.py"]
