# macOS Platform Adapter (Darwin)

Planned native helper (`screenlog-darwin-helper`, Swift) invoked via newline-delimited JSON IPC from Go:
- Capture: `ScreenCaptureKit` (`SCStream`), requires `NSScreenCaptureUsageDescription` and TCC Screen Recording permission.
- Encoding: `VideoToolbox` `VTCompressionSession` (`hevc_hvc1`).
- OCR: `Vision` `VNRecognizeTextRequest` (`.accurate`, revision 3, 33 languages).
- Pause signals: `NSWorkspace.screensDidSleepNotification`, `NSWorkspace.willSleepNotification`, distributed screen-lock notification (`com.apple.screenIsLocked` / `com.apple.screenIsUnlocked`).
- Tray: `NSStatusItem` menu bar icon.
