FROM python:3.12-slim

WORKDIR /app
COPY contracts /tmp/contracts
COPY sdk/python/pyproject.toml sdk/python/README.md /tmp/sdk/python/
COPY sdk/python/src /tmp/sdk/python/src
RUN --mount=type=cache,target=/root/.cache/pip \
    pip install /tmp/sdk/python "psycopg[binary]>=3.2" && rm -rf /tmp/sdk /tmp/contracts

ARG MANIFEST=manifest-probe.yaml
ARG REGISTRY=127.0.0.1:5000
COPY tools/acceptance/probe/${MANIFEST} /alterme/manifest.yaml
RUN sed -i "s|127.0.0.1:5000|${REGISTRY}|g" /alterme/manifest.yaml
COPY tools/acceptance/probe/app.py tools/acceptance/probe/demo_check.py /app/

USER 10001:10001
ENTRYPOINT ["python", "/app/app.py"]
