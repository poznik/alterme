FROM python:3.12-slim

ARG MANIFEST=manifest-probe.yaml
ARG REGISTRY=127.0.0.1:5000

WORKDIR /app
COPY contracts /tmp/contracts
COPY sdk/python /tmp/sdk/python
RUN pip install --no-cache-dir /tmp/sdk/python "psycopg[binary]>=3.2" && rm -rf /tmp/sdk /tmp/contracts

COPY tools/acceptance/probe/${MANIFEST} /alterme/manifest.yaml
RUN sed -i "s|127.0.0.1:5000|${REGISTRY}|g" /alterme/manifest.yaml
COPY tools/acceptance/probe/app.py /app/app.py

USER 10001:10001
ENTRYPOINT ["python", "/app/app.py"]
