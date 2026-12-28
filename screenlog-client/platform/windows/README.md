# Windows Platform Adapter (Unverified)

> Status: **Not verified on this macOS build host.**

Planned Windows implementation:
- Capture: Windows Graphics Capture (WGC) API.
- Encoding: Media Foundation hardware H.265 encoder, fallback to software `libsvtav1` (AV1).
- OCR: `Windows.Media.Ocr.OcrEngine` (installed language packs) with optional `PP-OCRv5` ONNX Runtime pack.
- Pause signals: `WTSRegisterSessionNotification` (`WTS_SESSION_LOCK` / `WTS_SESSION_UNLOCK`) and `RegisterPowerSettingNotification` (`GUID_MONITOR_POWER_ON`).
- Tray: `Shell_NotifyIconW` system tray icon.
