# Self-Hosting Notes

- Bind behind a TLS-terminating reverse proxy (Caddy/nginx) when exposing beyond `127.0.0.1`.
- Always set `SCREENLOG_SERVER_TOKEN` to a high-entropy random secret (`openssl rand -hex 32`).
- In `e2ee` mode, the server never receives the client's master key or plaintext video segments.
- This repository contains no live deployment configs, cloud credentials, or public ports.
