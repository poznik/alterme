FROM python:3.12-slim

WORKDIR /app
COPY contracts /tmp/contracts
COPY sdk/python/pyproject.toml sdk/python/README.md /tmp/sdk/python/
COPY sdk/python/src /tmp/sdk/python/src
RUN --mount=type=cache,target=/root/.cache/pip \
    pip install /tmp/sdk/python "aiohttp>=3.12,<4" "icalendar>=6,<7" && rm -rf /tmp/sdk /tmp/contracts

ARG REGISTRY=127.0.0.1:5000
COPY modules/collector-caldav/alterme.yaml /alterme/manifest.yaml
RUN sed -i "s|127.0.0.1:5000|${REGISTRY}|g" /alterme/manifest.yaml
COPY modules/collector-caldav/*.py /app/

USER 10001:10001
ENTRYPOINT ["python", "/app/collector.py"]
