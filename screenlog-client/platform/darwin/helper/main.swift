import Accelerate
import AppKit
import AVFoundation
import CoreGraphics
import CoreMedia
import CoreVideo
import Foundation
import ImageIO
import ScreenCaptureKit
import UniformTypeIdentifiers
import VideoToolbox
import Vision

// MARK: - JSON Helpers

private let outputLock = NSLock()

private func emitJSON(_ obj: [String: Any]) {
    guard let data = try? JSONSerialization.data(withJSONObject: obj, options: []),
          let line = String(data: data, encoding: .utf8) else {
        return
    }
    outputLock.lock()
    FileHandle.standardOutput.write(Data((line + "\n").utf8))
    outputLock.unlock()
}

private func emitError(_ message: String) {
    FileHandle.standardError.write(Data((message + "\n").utf8))
}

private func nowMs() -> Int64 {
    return Int64(Date().timeIntervalSince1970 * 1000.0)
}

private func argValue(_ flag: String, args: [String]) -> String? {
    guard let idx = args.firstIndex(of: flag), idx + 1 < args.count else {
        return nil
    }
    return args[idx + 1]
}

// MARK: - System State Queries

private func isScreenLocked() -> Bool {
    guard let dict = CGSessionCopyCurrentDictionary() as? [String: Any] else {
        return false
    }
    if let locked = dict["CGSSessionScreenIsLocked"] as? Bool {
        return locked
    }
    if let lockedNum = dict["CGSSessionScreenIsLocked"] as? NSNumber {
        return lockedNum.boolValue
    }
    return false
}

private func frontmostWindowInfo() -> (appName: String, bundleID: String, windowTitle: String) {
    guard let app = NSWorkspace.shared.frontmostApplication else {
        return ("", "", "")
    }
    let appName = app.localizedName ?? ""
    let bundleID = app.bundleIdentifier ?? ""
    let pid = app.processIdentifier
    var windowTitle = ""

    if let infoList = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements], kCGNullWindowID) as? [[String: Any]] {
        for info in infoList {
            guard let ownerPID = info[kCGWindowOwnerPID as String] as? pid_t, ownerPID == pid else {
                continue
            }
            let layer = (info[kCGWindowLayer as String] as? Int) ?? -1
            if layer != 0 {
                continue
            }
            if let title = info[kCGWindowName as String] as? String, !title.isEmpty {
                windowTitle = title
                break
            }
        }
    }
    return (appName, bundleID, windowTitle)
}

// MARK: - Mode: --check-permission

private func runCheckPermission() {
    let granted = CGPreflightScreenCaptureAccess()
    let info = frontmostWindowInfo()
    emitJSON([
        "screen_recording_granted": granted,
        "screen_locked": isScreenLocked(),
        "frontmost_app": info.appName,
        "bundle_id": info.bundleID,
        "window_title": info.windowTitle,
        "macos_version": ProcessInfo.processInfo.operatingSystemVersionString,
    ])
}

// MARK: - Mode: --encode (Hardware VideoToolbox HEVC fragmented MP4)

private func runEncode(args: [String]) -> Int32 {
    guard let outPath = argValue("--out", args: args),
          let widthStr = argValue("--width", args: args), let width = Int(widthStr),
          let heightStr = argValue("--height", args: args), let height = Int(heightStr),
          width > 0, height > 0 else {
        emitError("usage: --encode --out <path> --width <W> --height <H> [--fps 1] [--quality 65] [--gop 60] [--frag-sec 10]")
        return 2
    }
    let fps = max(0.1, Double(argValue("--fps", args: args) ?? "1.0") ?? 1.0)
    let qualityPct = min(100, max(10, Int(argValue("--quality", args: args) ?? "65") ?? 65))
    let gop = max(1, Int(argValue("--gop", args: args) ?? "60") ?? 60)
    let fragSec = max(1, Int(argValue("--frag-sec", args: args) ?? "10") ?? 10)

    let outURL = URL(fileURLWithPath: outPath)
    try? FileManager.default.removeItem(at: outURL)

    let writer: AVAssetWriter
    do {
        writer = try AVAssetWriter(outputURL: outURL, fileType: .mp4)
    } catch {
        emitJSON(["ok": false, "error": "AVAssetWriter init failed: \(error.localizedDescription)"])
        return 1
    }

    // Fragmented MP4 ensures crash resilience: flushed fragments remain playable
    // even if the process dies before finishWriting().
    writer.movieFragmentInterval = CMTime(seconds: Double(fragSec), preferredTimescale: 600)
    writer.shouldOptimizeForNetworkUse = false

    let compressionProps: [String: Any] = [
        kVTCompressionPropertyKey_Quality as String: Double(qualityPct) / 100.0,
        kVTCompressionPropertyKey_MaxKeyFrameInterval as String: gop,
        kVTCompressionPropertyKey_ExpectedFrameRate as String: fps,
        kVTCompressionPropertyKey_AllowFrameReordering as String: false,
        kVTCompressionPropertyKey_RealTime as String: true,
        kVTCompressionPropertyKey_ProfileLevel as String: kVTProfileLevel_HEVC_Main_AutoLevel as String,
    ]
    let videoSettings: [String: Any] = [
        AVVideoCodecKey: AVVideoCodecType.hevc,
        AVVideoWidthKey: width,
        AVVideoHeightKey: height,
        AVVideoCompressionPropertiesKey: compressionProps,
    ]

    let input = AVAssetWriterInput(mediaType: .video, outputSettings: videoSettings)
    input.expectsMediaDataInRealTime = true

    let sourceAttrs: [String: Any] = [
        kCVPixelBufferPixelFormatTypeKey as String: Int(kCVPixelFormatType_32BGRA),
        kCVPixelBufferWidthKey as String: width,
        kCVPixelBufferHeightKey as String: height,
        kCVPixelBufferIOSurfacePropertiesKey as String: [:] as [String: Any],
    ]
    let adaptor = AVAssetWriterInputPixelBufferAdaptor(
        assetWriterInput: input,
        sourcePixelBufferAttributes: sourceAttrs
    )

    guard writer.canAdd(input) else {
        emitJSON(["ok": false, "error": "cannot add HEVC video input to AVAssetWriter"])
        return 1
    }
    writer.add(input)

    guard writer.startWriting() else {
        emitJSON(["ok": false, "error": "writer startWriting failed: \(writer.error?.localizedDescription ?? "unknown")"])
        return 1
    }
    writer.startSession(atSourceTime: .zero)

    let stdinFD = FileHandle.standardInput.fileDescriptor
    let frameBytes = width * height * 4
    var rgbaBuf = Data(count: frameBytes)
    var headerBuf = Data(count: 8)
    var frameCount: Int = 0
    var firstTSMs: Int64 = -1
    var lastPTS: CMTime = .invalid

    func readExact(_ buf: inout Data, count: Int) -> Bool {
        var total = 0
        let ok = buf.withUnsafeMutableBytes { rawPtr -> Bool in
            guard let base = rawPtr.baseAddress else { return false }
            while total < count {
                let n = read(stdinFD, base.advanced(by: total), count - total)
                if n <= 0 {
                    return false
                }
                total += n
            }
            return true
        }
        return ok
    }

    let frameDuration = CMTime(seconds: 1.0 / fps, preferredTimescale: 600)

    while readExact(&headerBuf, count: 8) {
        let tsMs: Int64 = headerBuf.withUnsafeBytes { ptr in
            Int64(littleEndian: ptr.loadUnaligned(as: Int64.self))
        }
        if tsMs < 0 {
            break
        }
        if !readExact(&rgbaBuf, count: frameBytes) {
            emitError("truncated RGBA frame on stdin")
            break
        }

        while !input.isReadyForMoreMediaData {
            usleep(1000)
        }

        guard let pool = adaptor.pixelBufferPool else {
            emitJSON(["ok": false, "error": "pixelBufferPool unavailable"])
            return 1
        }
        var pbOpt: CVPixelBuffer?
        let status = CVPixelBufferPoolCreatePixelBuffer(nil, pool, &pbOpt)
        guard status == kCVReturnSuccess, let pb = pbOpt else {
            emitJSON(["ok": false, "error": "CVPixelBufferPoolCreatePixelBuffer failed: \(status)"])
            return 1
        }

        CVPixelBufferLockBaseAddress(pb, [])
        if let dstBase = CVPixelBufferGetBaseAddress(pb) {
            let dstBytesPerRow = CVPixelBufferGetBytesPerRow(pb)
            let srcBytesPerRow = width * 4
            rgbaBuf.withUnsafeMutableBytes { srcRaw in
                guard let srcBase = srcRaw.baseAddress else { return }
                var srcImg = vImage_Buffer(
                    data: srcBase,
                    height: vImagePixelCount(height),
                    width: vImagePixelCount(width),
                    rowBytes: srcBytesPerRow
                )
                var dstImg = vImage_Buffer(
                    data: dstBase,
                    height: vImagePixelCount(height),
                    width: vImagePixelCount(width),
                    rowBytes: dstBytesPerRow
                )
                // Permute RGBA [0,1,2,3] -> BGRA [2,1,0,3]
                let permuteMap: [UInt8] = [2, 1, 0, 3]
                vImagePermuteChannels_ARGB8888(&srcImg, &dstImg, permuteMap, vImage_Flags(kvImageNoFlags))
            }
        }
        CVPixelBufferUnlockBaseAddress(pb, [])

        if firstTSMs < 0 {
            firstTSMs = tsMs
        }
        // Use monotonic frame index timing at configured fps so segments scrub smoothly
        // and duplicate timestamps never confuse AVAssetWriter.
        let pts = CMTimeMultiply(frameDuration, multiplier: Int32(frameCount))
        if lastPTS.isValid && CMTimeCompare(pts, lastPTS) <= 0 {
            lastPTS = CMTimeAdd(lastPTS, frameDuration)
        } else {
            lastPTS = pts
        }

        if !adaptor.append(pb, withPresentationTime: lastPTS) {
            emitJSON(["ok": false, "error": "adaptor.append failed: \(writer.error?.localizedDescription ?? "unknown")"])
            writer.cancelWriting()
            return 1
        }
        frameCount += 1
    }

    if frameCount == 0 {
        writer.cancelWriting()
        try? FileManager.default.removeItem(at: outURL)
        emitJSON(["ok": false, "error": "no frames received"])
        return 1
    }

    input.markAsFinished()
    let sem = DispatchSemaphore(value: 0)
    writer.finishWriting {
        sem.signal()
    }
    sem.wait()

    if writer.status != .completed {
        emitJSON(["ok": false, "error": "finishWriting failed: \(writer.error?.localizedDescription ?? "unknown")"])
        return 1
    }

    let fileSize = (try? FileManager.default.attributesOfItem(atPath: outPath)[.size] as? NSNumber)?.int64Value ?? 0
    emitJSON([
        "ok": true,
        "path": outPath,
        "codec": "hevc_hvc1",
        "frame_count": frameCount,
        "width": width,
        "height": height,
        "bytes": fileSize,
    ])
    return 0
}

// MARK: - Mode: --capture (ScreenCaptureKit + Pause/Sleep/Lock Events)

private final class CaptureDaemon: @unchecked Sendable {
    private let fps: Double
    private let targetDisplayID: Int
    private let stagingDir: String
    private let stateLock = NSLock()
    private var pausedByController = false
    private var pausedReasons = Set<String>()
    private var excludedApps = Set<String>()
    private var excludedBundles = Set<String>()
    private var stopping = false
    private var seq: Int64 = 0
    private var hasPermission = false
    private var cachedDisplay: SCDisplay?
    private var inFlight = false

    init(fps: Double, displayID: Int, stagingDir: String) {
        self.fps = max(0.1, min(5.0, fps))
        self.targetDisplayID = displayID
        self.stagingDir = stagingDir
    }

    private func setReason(_ reason: String, active: Bool) {
        stateLock.lock()
        let changed: Bool
        if active {
            changed = pausedReasons.insert(reason).inserted
        } else {
            changed = pausedReasons.remove(reason) != nil
        }
        stateLock.unlock()
        if changed {
            emitJSON([
                "type": "event",
                "event": "pause",
                "reason": reason,
                "active": active,
                "ts_ms": nowMs(),
            ])
        }
    }

    private func isPaused() -> Bool {
        stateLock.lock()
        defer { stateLock.unlock() }
        return pausedByController || !pausedReasons.isEmpty || stopping
    }

    private func isExcluded(appName: String, bundleID: String) -> Bool {
        let n = appName.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let b = bundleID.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        stateLock.lock()
        defer { stateLock.unlock() }
        if !n.isEmpty && excludedApps.contains(n) {
            return true
        }
        if !b.isEmpty {
            if excludedBundles.contains(b) {
                return true
            }
            for blocked in excludedBundles {
                if b.hasPrefix(blocked + ".") {
                    return true
                }
            }
        }
        return false
    }

    private func startObservers() {
        let wsCenter = NSWorkspace.shared.notificationCenter
        wsCenter.addObserver(forName: NSWorkspace.screensDidSleepNotification, object: nil, queue: .main) { [weak self] _ in
            self?.setReason("display_off", active: true)
        }
        wsCenter.addObserver(forName: NSWorkspace.screensDidWakeNotification, object: nil, queue: .main) { [weak self] _ in
            self?.setReason("display_off", active: false)
        }
        wsCenter.addObserver(forName: NSWorkspace.willSleepNotification, object: nil, queue: .main) { [weak self] _ in
            self?.setReason("sleep", active: true)
        }
        wsCenter.addObserver(forName: NSWorkspace.didWakeNotification, object: nil, queue: .main) { [weak self] _ in
            self?.setReason("sleep", active: false)
        }

        let distCenter = DistributedNotificationCenter.default()
        distCenter.addObserver(forName: NSNotification.Name("com.apple.screenIsLocked"), object: nil, queue: .main) { [weak self] _ in
            self?.setReason("lock", active: true)
        }
        distCenter.addObserver(forName: NSNotification.Name("com.apple.screenIsUnlocked"), object: nil, queue: .main) { [weak self] _ in
            self?.setReason("lock", active: false)
        }

        if isScreenLocked() {
            setReason("lock", active: true)
        }
    }

    private func startControlReader() {
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            while let line = readLine(strippingNewline: true) {
                guard let self = self else { return }
                guard let data = line.data(using: .utf8),
                      let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
                      let cmd = obj["cmd"] as? String else {
                    continue
                }
                switch cmd {
                case "pause":
                    let active = (obj["active"] as? Bool) ?? false
                    self.stateLock.lock()
                    self.pausedByController = active
                    self.stateLock.unlock()
                case "set_excluded":
                    let apps = (obj["apps"] as? [String]) ?? []
                    let bundles = (obj["bundle_ids"] as? [String]) ?? []
                    self.stateLock.lock()
                    self.excludedApps = Set(apps.map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }.filter { !$0.isEmpty })
                    self.excludedBundles = Set(bundles.map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }.filter { !$0.isEmpty })
                    self.stateLock.unlock()
                case "stop":
                    self.stateLock.lock()
                    self.stopping = true
                    self.stateLock.unlock()
                    DispatchQueue.main.async {
                        CFRunLoopStop(CFRunLoopGetMain())
                    }
                    return
                default:
                    break
                }
            }
            // stdin closed -> graceful shutdown
            DispatchQueue.main.async {
                CFRunLoopStop(CFRunLoopGetMain())
            }
        }
    }

    private func captureTick() {
        if isPaused() {
            return
        }
        let info = frontmostWindowInfo()
        if isExcluded(appName: info.appName, bundleID: info.bundleID) {
            emitJSON([
                "type": "event",
                "event": "excluded",
                "app_name": info.appName,
                "bundle_id": info.bundleID,
                "ts_ms": nowMs(),
            ])
            return
        }
        if !CGPreflightScreenCaptureAccess() {
            if hasPermission {
                hasPermission = false
            }
            return
        }
        hasPermission = true

        stateLock.lock()
        if inFlight {
            stateLock.unlock()
            return
        }
        inFlight = true
        seq += 1
        let currentSeq = seq
        stateLock.unlock()

        Task {
            defer {
                self.stateLock.withLock {
                    self.inFlight = false
                }
            }
            do {
                let content = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true)
                guard !content.displays.isEmpty else {
                    return
                }
                let displayIndex = max(0, min(self.targetDisplayID - 1, content.displays.count - 1))
                let display = content.displays[displayIndex]
                let filter = SCContentFilter(display: display, excludingWindows: [])
                let cfg = SCStreamConfiguration()
                cfg.width = display.width
                cfg.height = display.height
                cfg.showsCursor = true
                cfg.capturesAudio = false

                let cgImg = try await SCScreenshotManager.captureImage(contentFilter: filter, configuration: cfg)
                let framePath = (self.stagingDir as NSString).appendingPathComponent("cap-\(currentSeq).png")
                let url = URL(fileURLWithPath: framePath)
                guard let dest = CGImageDestinationCreateWithURL(url as CFURL, UTType.png.identifier as CFString, 1, nil) else {
                    return
                }
                CGImageDestinationAddImage(dest, cgImg, nil)
                guard CGImageDestinationFinalize(dest) else {
                    return
                }
                // Re-check exclusion after async capture so a fast switch to a password
                // manager never leaks pixels.
                let afterInfo = frontmostWindowInfo()
                if self.isExcluded(appName: afterInfo.appName, bundleID: afterInfo.bundleID) || self.isPaused() {
                    try? FileManager.default.removeItem(at: url)
                    return
                }
                emitJSON([
                    "type": "frame",
                    "ts_ms": nowMs(),
                    "display_id": self.targetDisplayID,
                    "app_name": info.appName,
                    "bundle_id": info.bundleID,
                    "window_title": info.windowTitle,
                    "path": framePath,
                    "width": cgImg.width,
                    "height": cgImg.height,
                ])
            } catch {
                emitJSON([
                    "type": "event",
                    "event": "capture_error",
                    "error": error.localizedDescription,
                    "ts_ms": nowMs(),
                ])
            }
        }
    }

    func run() -> Int32 {
        try? FileManager.default.createDirectory(atPath: stagingDir, withIntermediateDirectories: true)
        startObservers()
        startControlReader()

        hasPermission = CGPreflightScreenCaptureAccess()
        if !hasPermission && (CommandLine.arguments.first ?? "").contains(".app/Contents/") {
            // Shows the system prompt once and adds ScreenLog to the settings list.
            _ = CGRequestScreenCaptureAccess()
        }
        emitJSON([
            "type": "event",
            "event": "ready",
            "screen_recording_granted": hasPermission,
            "screen_locked": isScreenLocked(),
            "ts_ms": nowMs(),
        ])
        if !hasPermission {
            emitJSON([
                "type": "event",
                "event": "permission_missing",
                "reason": "screen_recording",
                "ts_ms": nowMs(),
            ])
        }

        let interval = 1.0 / fps
        let timer = Timer.scheduledTimer(withTimeInterval: interval, repeats: true) { [weak self] _ in
            self?.captureTick()
        }
        RunLoop.main.add(timer, forMode: .common)
        CFRunLoopRun()
        timer.invalidate()
        return 0
    }
}

// MARK: - Mode: --ocr (Persistent Vision VNRecognizeTextRequest daemon)

private func detectPrimaryScript(_ text: String) -> String {
    var cjkCount = 0
    var kanaCount = 0
    var hangulCount = 0
    var latinCount = 0
    var cyrillicCount = 0
    var arabicCount = 0
    for scalar in text.unicodeScalars {
        let v = scalar.value
        if (0x3040...0x30FF).contains(v) {
            kanaCount += 1
        } else if (0xAC00...0xD7AF).contains(v) || (0x1100...0x11FF).contains(v) {
            hangulCount += 1
        } else if (0x4E00...0x9FFF).contains(v) || (0x3400...0x4DBF).contains(v) {
            cjkCount += 1
        } else if (0x0400...0x04FF).contains(v) {
            cyrillicCount += 1
        } else if (0x0600...0x06FF).contains(v) {
            arabicCount += 1
        } else if (0x0041...0x005A).contains(v) || (0x0061...0x007A).contains(v) || (0x00C0...0x024F).contains(v) {
            latinCount += 1
        }
    }
    var scripts: [String] = []
    if cjkCount > 0 { scripts.append("han") }
    if kanaCount > 0 { scripts.append("ja") }
    if hangulCount > 0 { scripts.append("ko") }
    if cyrillicCount > 0 { scripts.append("cyrl") }
    if arabicCount > 0 { scripts.append("arab") }
    if latinCount > 0 { scripts.append("latin") }
    if scripts.isEmpty { return "" }
    if scripts.count > 1 {
        return "mul:" + scripts.joined(separator: "+")
    }
    return scripts[0]
}

private func runOCRDaemon(args: [String]) -> Int32 {
    let defaultLevel = (argValue("--level", args: args) ?? "accurate").lowercased()
    var supported: [String] = []
    let probe = VNRecognizeTextRequest()
    if #available(macOS 13.0, *) {
        probe.revision = VNRecognizeTextRequestRevision3
    }
    probe.recognitionLevel = defaultLevel == "fast" ? .fast : .accurate
    if let langs = try? probe.supportedRecognitionLanguages() {
        supported = langs
    }
    let engineName = defaultLevel == "fast" ? "apple_vision_fast" : "apple_vision_accurate"
    emitJSON([
        "type": "event",
        "event": "ready",
        "engine": engineName,
        "supported_languages": supported,
        "ts_ms": nowMs(),
    ])

    while let line = readLine(strippingNewline: true) {
        let trimmed = line.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty {
            continue
        }
        guard let data = trimmed.data(using: .utf8),
              let reqObj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            emitJSON(["ok": false, "error": "invalid json request"])
            continue
        }
        if let cmd = reqObj["cmd"] as? String, cmd == "stop" {
            return 0
        }
        let reqID = (reqObj["id"] as? String) ?? ""
        guard let path = reqObj["path"] as? String, !path.isEmpty else {
            emitJSON(["id": reqID, "ok": false, "engine": engineName, "error": "missing image path"])
            continue
        }
        let autoDetect = (reqObj["auto_detect"] as? Bool) ?? true
        let languages = (reqObj["languages"] as? [String]) ?? []
        let levelStr = ((reqObj["level"] as? String) ?? defaultLevel).lowercased()
        let curEngine = levelStr == "fast" ? "apple_vision_fast" : "apple_vision_accurate"

        let startNS = DispatchTime.now().uptimeNanoseconds
        let url = URL(fileURLWithPath: path)
        guard let src = CGImageSourceCreateWithURL(url as CFURL, nil),
              let cgImg = CGImageSourceCreateImageAtIndex(src, 0, nil) else {
            emitJSON(["id": reqID, "ok": false, "engine": curEngine, "error": "failed to load image"])
            continue
        }

        let request = VNRecognizeTextRequest()
        if #available(macOS 13.0, *) {
            request.revision = VNRecognizeTextRequestRevision3
        }
        request.recognitionLevel = levelStr == "fast" ? .fast : .accurate
        request.usesLanguageCorrection = true
        if autoDetect {
            request.automaticallyDetectsLanguage = true
        } else if !languages.isEmpty {
            request.automaticallyDetectsLanguage = false
            request.recognitionLanguages = languages
        } else {
            request.automaticallyDetectsLanguage = true
        }

        let handler = VNImageRequestHandler(cgImage: cgImg, options: [:])
        do {
            try handler.perform([request])
            let observations = request.results ?? []
            var blocks: [[String: Any]] = []
            var lines: [(yTop: Double, xLeft: Double, text: String, conf: Float, box: [Double])] = []

            for obs in observations {
                guard let candidate = obs.topCandidates(1).first else {
                    continue
                }
                let text = candidate.string.trimmingCharacters(in: .whitespacesAndNewlines)
                if text.isEmpty {
                    continue
                }
                let bb = obs.boundingBox
                // Convert Vision bottom-left normalized coords to top-left [x, y, w, h].
                let x = max(0.0, min(1.0, Double(bb.origin.x)))
                let yTop = max(0.0, min(1.0, 1.0 - Double(bb.origin.y) - Double(bb.size.height)))
                let w = max(0.0, min(1.0, Double(bb.size.width)))
                let h = max(0.0, min(1.0, Double(bb.size.height)))
                lines.append((yTop: yTop, xLeft: x, text: text, conf: candidate.confidence, box: [x, yTop, w, h]))
            }

            // Sort top-to-bottom (grouping text on roughly the same visual line), then left-to-right.
            lines.sort { a, b in
                if abs(a.yTop - b.yTop) < 0.012 {
                    return a.xLeft < b.xLeft
                }
                return a.yTop < b.yTop
            }

            var fullLines: [String] = []
            for item in lines {
                fullLines.append(item.text)
                blocks.append([
                    "text": item.text,
                    "confidence": item.conf,
                    "box": item.box,
                ])
            }
            let fullText = fullLines.joined(separator: "\n")
            let elapsedMS = Int64((DispatchTime.now().uptimeNanoseconds - startNS) / 1_000_000)
            emitJSON([
                "id": reqID,
                "ok": true,
                "engine": curEngine,
                "full_text": fullText,
                "blocks": blocks,
                "detected_lang": detectPrimaryScript(fullText),
                "latency_ms": elapsedMS,
            ])
        } catch {
            let elapsedMS = Int64((DispatchTime.now().uptimeNanoseconds - startNS) / 1_000_000)
            emitJSON([
                "id": reqID,
                "ok": false,
                "engine": curEngine,
                "error": error.localizedDescription,
                "latency_ms": elapsedMS,
            ])
        }
    }
    return 0
}

// MARK: - Mode: --extract-frame (Hardware AVAssetImageGenerator JPEG extraction)

private func runExtractFrame(args: [String]) -> Int32 {
    guard let inPath = argValue("--input", args: args),
          let outPath = argValue("--out", args: args) else {
        emitJSON(["ok": false, "error": "usage: --extract-frame --input <mp4> --out <jpg> [--frame 0] [--total 1] [--quality 82] [--max-width 1920]"])
        return 2
    }
    let frameIdx = max(0, Int(argValue("--frame", args: args) ?? "0") ?? 0)
    let totalFrames = max(1, Int(argValue("--total", args: args) ?? "1") ?? 1)
    let qualityPct = min(100, max(20, Int(argValue("--quality", args: args) ?? "82") ?? 82))
    let maxWidth = max(320, Int(argValue("--max-width", args: args) ?? "1920") ?? 1920)

    let inURL = URL(fileURLWithPath: inPath)
    let asset = AVURLAsset(url: inURL)
    let dur = CMTimeGetSeconds(asset.duration)
    let clampedIdx = min(frameIdx, totalFrames - 1)
    let targetSec: Double
    if dur.isFinite && dur > 0 {
        // Sample inside the frame's presentation slot so exact-time seeking lands reliably.
        let step = dur / Double(totalFrames)
        targetSec = min(max(0.0, dur - 0.001), (Double(clampedIdx) + 0.05) * step)
    } else {
        targetSec = Double(clampedIdx)
    }

    let gen = AVAssetImageGenerator(asset: asset)
    gen.appliesPreferredTrackTransform = true
    gen.requestedTimeToleranceBefore = CMTime(seconds: 0.25, preferredTimescale: 600)
    gen.requestedTimeToleranceAfter = CMTime(seconds: 0.25, preferredTimescale: 600)
    gen.maximumSize = CGSize(width: maxWidth, height: maxWidth)

    let targetTime = CMTime(seconds: targetSec, preferredTimescale: 600)
    var actualTime = CMTime.zero
    do {
        let cgImg = try gen.copyCGImage(at: targetTime, actualTime: &actualTime)
        let outURL = URL(fileURLWithPath: outPath)
        guard let dest = CGImageDestinationCreateWithURL(outURL as CFURL, UTType.jpeg.identifier as CFString, 1, nil) else {
            emitJSON(["ok": false, "error": "failed to create JPEG destination"])
            return 1
        }
        let props: [CFString: Any] = [
            kCGImageDestinationLossyCompressionQuality: Double(qualityPct) / 100.0,
        ]
        CGImageDestinationAddImage(dest, cgImg, props as CFDictionary)
        guard CGImageDestinationFinalize(dest) else {
            emitJSON(["ok": false, "error": "failed to finalize JPEG"])
            return 1
        }
        emitJSON([
            "ok": true,
            "path": outPath,
            "width": cgImg.width,
            "height": cgImg.height,
            "actual_sec": CMTimeGetSeconds(actualTime),
        ])
        return 0
    } catch {
        emitJSON(["ok": false, "error": "copyCGImage failed: \(error.localizedDescription)"])
        return 1
    }
}

// MARK: - Mode: --tray (Native NSStatusItem Menu Bar Controller)

private final class TrayController: NSObject, NSMenuDelegate {
    private let statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    private let menu = NSMenu()

    private let statusHeaderItem = NSMenuItem(title: "状态：初始化中", action: nil, keyEquivalent: "")
    private let togglePauseItem = NSMenuItem(title: "暂停录制", action: #selector(handleTogglePause), keyEquivalent: "p")
    private let openUIItem = NSMenuItem(title: "打开回溯", action: #selector(handleOpenUI), keyEquivalent: "o")
    private let openSettingsItem = NSMenuItem(title: "设置…", action: #selector(handleOpenSettings), keyEquivalent: ",")
    private let autostartItem = NSMenuItem(title: "开机自启", action: #selector(handleToggleAutostart), keyEquivalent: "")
    private let versionItem = NSMenuItem(title: "版本", action: nil, keyEquivalent: "")
    private let checkUpdateItem = NSMenuItem(title: "检查更新…", action: #selector(handleCheckUpdate), keyEquivalent: "")
    private let quitItem = NSMenuItem(title: "退出 ScreenLog", action: #selector(handleQuit), keyEquivalent: "q")

    private var running = false
    private var paused = false
    private var autostart = false

    func start() {
        let app = NSApplication.shared
        app.setActivationPolicy(.accessory)

        statusHeaderItem.isEnabled = false
        togglePauseItem.target = self
        openUIItem.target = self
        openSettingsItem.target = self
        autostartItem.target = self
        quitItem.target = self
        versionItem.isEnabled = false
        checkUpdateItem.target = self

        menu.delegate = self
        menu.addItem(statusHeaderItem)
        menu.addItem(togglePauseItem)
        menu.addItem(NSMenuItem.separator())
        menu.addItem(openUIItem)
        menu.addItem(openSettingsItem)
        menu.addItem(NSMenuItem.separator())
        menu.addItem(autostartItem)
        menu.addItem(NSMenuItem.separator())
        menu.addItem(versionItem)
        menu.addItem(checkUpdateItem)
        menu.addItem(NSMenuItem.separator())
        menu.addItem(quitItem)

        statusItem.menu = menu
        applyIconAndLabels(statusText: "状态：启动中")

        startStdinReader()
        emitJSON(["event": "ready"])
        app.run()
    }

    private func applyIconAndLabels(statusText: String?) {
        if let txt = statusText, !txt.isEmpty {
            statusHeaderItem.title = txt
        }
        if !running {
            togglePauseItem.title = "开始录制"
            togglePauseItem.isEnabled = true
        } else if paused {
            togglePauseItem.title = "开始录制"
            togglePauseItem.isEnabled = true
        } else {
            togglePauseItem.title = "暂停录制"
            togglePauseItem.isEnabled = true
        }
        autostartItem.state = autostart ? .on : .off

        if let button = statusItem.button {
            let symbolName = (running && !paused) ? "record.circle.fill" : "pause.circle"
            let desc = (running && !paused) ? "ScreenLog 录制中" : "ScreenLog 已暂停"
            if let img = NSImage(systemSymbolName: symbolName, accessibilityDescription: desc) {
                img.isTemplate = true
                button.image = img
                button.title = ""
            } else {
                button.image = nil
                button.title = (running && !paused) ? "SL●" : "SL"
            }
            button.toolTip = statusHeaderItem.title
        }
    }

    private func startStdinReader() {
        DispatchQueue.global(qos: .userInteractive).async { [weak self] in
            while let line = readLine(strippingNewline: true) {
                guard let data = line.data(using: .utf8),
                      let obj = try? JSONSerialization.jsonObject(with: data, options: []) as? [String: Any],
                      let cmd = obj["cmd"] as? String else {
                    continue
                }
                DispatchQueue.main.async {
                    guard let self = self else { return }
                    switch cmd {
                    case "state":
                        if let r = obj["running"] as? Bool { self.running = r }
                        if let p = obj["paused"] as? Bool { self.paused = p }
                        if let a = obj["autostart"] as? Bool { self.autostart = a }
                        let txt = obj["status_text"] as? String
                        if let version = obj["version"] as? String {
                            var title = "版本 " + version
                            if let update = obj["update_text"] as? String, !update.isEmpty {
                                title += " · " + update
                            }
                            self.versionItem.title = title
                        }
                        self.applyIconAndLabels(statusText: txt)
                    case "quit":
                        NSApplication.shared.terminate(nil)
                    default:
                        break
                    }
                }
            }
            // Parent closed stdin — exit cleanly.
            DispatchQueue.main.async {
                NSApplication.shared.terminate(nil)
            }
        }
    }

    @objc private func handleTogglePause() {
        emitJSON(["event": "action", "action": "toggle_pause"])
    }

    @objc private func handleOpenUI() {
        emitJSON(["event": "action", "action": "open_ui"])
    }

    @objc private func handleOpenSettings() {
        emitJSON(["event": "action", "action": "open_settings"])
    }

    @objc private func handleToggleAutostart() {
        emitJSON(["event": "action", "action": "toggle_autostart"])
    }

    @objc private func handleCheckUpdate() {
        emitJSON(["event": "action", "action": "check_update"])
    }

    @objc private func handleQuit() {
        emitJSON(["event": "action", "action": "quit"])
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.35) {
            NSApplication.shared.terminate(nil)
        }
    }
}

// MARK: - Entrypoint

let cliArgs = CommandLine.arguments
if cliArgs.contains("--check-permission") {
    runCheckPermission()
    exit(0)
} else if cliArgs.contains("--encode") {
    exit(runEncode(args: cliArgs))
} else if cliArgs.contains("--extract-frame") {
    exit(runExtractFrame(args: cliArgs))
} else if cliArgs.contains("--ocr") {
    exit(runOCRDaemon(args: cliArgs))
} else if cliArgs.contains("--tray") {
    let tray = TrayController()
    tray.start()
    exit(0)
} else if cliArgs.contains("--capture") {
    let fps = Double(argValue("--fps", args: cliArgs) ?? "1.0") ?? 1.0
    let displayID = Int(argValue("--display-id", args: cliArgs) ?? "1") ?? 1
    let stagingDir = argValue("--staging-dir", args: cliArgs) ?? NSTemporaryDirectory()
    let daemon = CaptureDaemon(fps: fps, displayID: displayID, stagingDir: stagingDir)
    exit(daemon.run())
} else {
    emitError("usage: screenlog-darwin-helper <--check-permission|--encode|--extract-frame|--ocr|--tray|--capture>")
    exit(2)
}
