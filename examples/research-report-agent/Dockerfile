FROM python:3.12-slim

RUN useradd --create-home --uid 10001 agent
WORKDIR /app

COPY sdk/python /tmp/sdk
RUN pip install --no-cache-dir /tmp/sdk && rm -rf /tmp/sdk
COPY examples/research-report-agent/main.py /app/main.py

USER 10001
ENTRYPOINT ["python", "/app/main.py"]

