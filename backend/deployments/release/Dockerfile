# A release: the compose file, the scripts and images.env with the digest of
# every image. build.sh assembles the directory this is built from.
FROM alpine:3.21
COPY . /release
ENTRYPOINT ["/release/install.sh"]
