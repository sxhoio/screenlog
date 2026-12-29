# Self-Hosting Notes

- Bind behind a TLS-terminating reverse proxy (Caddy/nginx) when exposing beyond `127.0.0.1`. `docker-compose.yml` binds to `127.0.0.1:48080` by default.
- Always set `SCREENLOG_SERVER_TOKEN` to a high-entropy random secret (`openssl rand -hex 32`).
- In `e2ee` mode, the server never receives the client's master key or plaintext video segments.
- For optional `relay_mode=s3`, pass credentials via environment variables (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, optional `AWS_SESSION_TOKEN`).
- For optional `relay_mode=gdrive`, supply your own OAuth 2.0 Desktop App `client_id` and run `screenlog-server gdrive-auth` to obtain a local `0600` token file.
- For optional `ocr_engine=onnx_ppocrv5`, an external ONNX runtime/model microservice can be hooked via `ocr_engine=external` (`SCREENLOG_OCR_EXTERNAL_URL`) or CLI wrapper via `ocr_engine=command` (`SCREENLOG_OCR_CMD`).
- This repository contains no live deployment configs, cloud credentials, or public ports.
