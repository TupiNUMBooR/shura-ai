# Dockerfile
FROM python:3.13-slim

ARG VERSION=dev
ENV VERSION=$VERSION

CMD ["sleep", "infinity"]
