# Only for run.sh: Go, and the Redis and Postgres that "gembo" starts. Not a
# deployment image, and it holds no code: the checkout is mounted.
FROM golang:1.26.12-bookworm
RUN apt-get update && apt-get install -y --no-install-recommends redis-server postgresql && rm -rf /var/lib/apt/lists/*
# initdb does not run as root.
RUN useradd --create-home probe && mkdir -p /home/probe/mod /home/probe/cache && chown -R probe /home/probe
USER probe
ENV GOMODCACHE=/home/probe/mod GOCACHE=/home/probe/cache
COPY entry.sh /usr/local/bin/liquidation-entry
ENTRYPOINT ["sh", "/usr/local/bin/liquidation-entry"]
