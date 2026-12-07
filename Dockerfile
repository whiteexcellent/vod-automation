FROM python:3.12-slim

ARG INSTALL_AI=0

ENV PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1 \
    PIP_NO_CACHE_DIR=1

RUN apt-get update \
    && apt-get install -y --no-install-recommends ffmpeg \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY requirements.txt requirements-ai.txt ./
RUN pip install --no-cache-dir -r requirements.txt \
    && if [ "$INSTALL_AI" = "1" ]; then pip install --no-cache-dir -r requirements-ai.txt; fi

RUN groupadd --system vod \
    && useradd --system --gid vod --home-dir /app --shell /usr/sbin/nologin vod \
    && mkdir -p /app/data /app/config \
    && chown -R vod:vod /app

COPY --chown=vod:vod . /app

USER vod

EXPOSE 8787

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD ["python", "-c", "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8787/health', timeout=3).read()"]

CMD ["python", "-u", "-m", "vod.app", "--config", "/app/config/config.json", "serve"]
