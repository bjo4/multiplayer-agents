FROM python:3.13-alpine
RUN adduser -D -u 10002 mcp
COPY server.py /srv/server.py
USER 10002:10002
ENTRYPOINT ["python", "-u", "/srv/server.py"]
