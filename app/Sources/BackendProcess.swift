import Foundation
import Combine

/// 管理 Go 后端子进程的生命周期，并对外暴露 Unix socket 路径。
final class BackendProcess: ObservableObject {
    enum State: Equatable {
        case stopped
        case starting
        case running
        case failed(String)
    }

    static let shared = BackendProcess()

    @Published private(set) var state: State = .stopped
    @Published private(set) var childPID: pid_t = 0

    private var process: Process?
    private var stdoutTask: Task<Void, Never>?
    private var stderrTask: Task<Void, Never>?
    private var logWriter: RotatingLogWriter?

    let socketPath: String
    let logURL: URL

    private init() {
        let fm = FileManager.default
        let support = fm.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!
            .appendingPathComponent("DJOneHubNative", isDirectory: true)
        try? fm.createDirectory(at: support, withIntermediateDirectories: true)
        try? fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: support.path)
        socketPath = support.appendingPathComponent("djonehub.sock").path
        logURL = support.appendingPathComponent("djonehub.log")

        UnixSocketURLProtocol.socketPath = socketPath
    }

    var binaryURL: URL? {
        Bundle.main.url(forResource: "djonehubd", withExtension: nil, subdirectory: "backend")
    }

    func start() {
        if case .running = state, process?.isRunning == true { return }
        guard let binary = binaryURL else {
            state = .failed("缺少后端程序 djonehubd")
            return
        }

        try? FileManager.default.removeItem(atPath: socketPath)

        let proc = Process()
        proc.executableURL = binary
        proc.arguments = ["-listen", "unix:\(socketPath)"]
        var environment = ProcessInfo.processInfo.environment
        environment["DJONEHUB_APP_TOKEN"] = LocalBackendAuthentication.appToken
        proc.environment = environment

        let outPipe = Pipe()
        let errPipe = Pipe()
        proc.standardOutput = outPipe
        proc.standardError = errPipe
        proc.terminationHandler = { [weak self] p in
            Task { @MainActor in
                guard let self else { return }
                self.process = nil
                self.childPID = 0
                if self.state == .running || self.state == .starting {
                    self.state = .stopped
                }
            }
        }

        logWriter?.close()
        let writer = RotatingLogWriter(logURL: logURL, streamCount: 2)
        logWriter = writer
        let banner = "\n--- djonehubd starting at \(ISO8601DateFormatter().string(from: Date())) ---\n"
        if let bannerData = banner.data(using: .utf8) {
            writer.write(bannerData)
        }

        stdoutTask = Task.detached(priority: .utility) { [weak self] in
            self?.drain(outPipe.fileHandleForReading, to: .standardOutput, logWriter: writer)
        }
        stderrTask = Task.detached(priority: .utility) { [weak self] in
            self?.drain(errPipe.fileHandleForReading, to: .standardError, logWriter: writer)
        }

        do {
            try proc.run()
        } catch {
            writer.close()
            if logWriter === writer {
                logWriter = nil
            }
            state = .failed("无法启动后端：\(error.localizedDescription)")
            return
        }

        process = proc
        childPID = proc.processIdentifier
        state = .starting

        Task { @MainActor [weak self] in
            guard let self else { return }
            // 等待 socket 就绪
            for _ in 0..<50 {
                if FileManager.default.fileExists(atPath: self.socketPath) {
                    self.state = .running
                    return
                }
                if !proc.isRunning {
                    self.state = .failed("后端进程提前退出，请查看日志")
                    return
                }
                try? await Task.sleep(nanoseconds: 100_000_000)
            }
            self.state = .failed("后端启动超时")
        }
    }

    func stop() {
        if let proc = process, proc.isRunning {
            proc.terminate()
        }
        stdoutTask?.cancel()
        stderrTask?.cancel()
    }

    private func drain(_ handle: FileHandle, to dest: FileHandle, logWriter: RotatingLogWriter) {
        defer {
            try? handle.close()
            logWriter.finishStream()
        }
        while true {
            let data = handle.availableData
            if data.isEmpty { break }
            logWriter.write(data)
            try? dest.write(contentsOf: data)
        }
    }
}

/// 线程安全、带大小轮转与 0600 权限约束的后端日志写入器。
final class RotatingLogWriter: @unchecked Sendable {
    let logURL: URL
    let backupURL: URL
    let maxBytes: UInt64

    private let lock = NSLock()
    private var fileHandle: FileHandle?
    private var currentBytes: UInt64 = 0
    private var remainingStreams: Int
    private var closed = false

    init(logURL: URL, maxBytes: UInt64 = 2 * 1024 * 1024, streamCount: Int = 2) {
        self.logURL = logURL
        self.backupURL = URL(fileURLWithPath: logURL.path + ".1")
        self.maxBytes = maxBytes
        self.remainingStreams = max(0, streamCount)
        lock.lock()
        openLocked(rotateIfOversized: true)
        lock.unlock()
    }

    func write(_ data: Data) {
        guard !data.isEmpty else { return }
        lock.lock()
        defer { lock.unlock() }
        guard !closed else { return }
        if fileHandle == nil {
            openLocked(rotateIfOversized: false)
        }
        if currentBytes > 0 && currentBytes + UInt64(data.count) > maxBytes {
            rotateLocked()
        }
        guard let handle = fileHandle else { return }
        do {
            try handle.write(contentsOf: data)
            currentBytes += UInt64(data.count)
        } catch {
            // 忽略单次写盘失败，避免阻塞子进程管道排空
        }
    }

    func finishStream() {
        lock.lock()
        defer { lock.unlock() }
        if remainingStreams > 0 {
            remainingStreams -= 1
        }
        if remainingStreams == 0 {
            closeLocked()
        }
    }

    func close() {
        lock.lock()
        defer { lock.unlock() }
        closeLocked()
    }

    private func openLocked(rotateIfOversized: Bool) {
        let fm = FileManager.default
        let dir = logURL.deletingLastPathComponent()
        try? fm.createDirectory(at: dir, withIntermediateDirectories: true)

        if rotateIfOversized,
           let attrs = try? fm.attributesOfItem(atPath: logURL.path),
           let size = attrs[.size] as? NSNumber,
           size.uint64Value >= maxBytes {
            rotateFilesLocked()
        }

        if !fm.fileExists(atPath: logURL.path) {
            fm.createFile(atPath: logURL.path, contents: nil, attributes: [.posixPermissions: 0o600])
        } else {
            try? fm.setAttributes([.posixPermissions: 0o600], ofItemAtPath: logURL.path)
        }

        guard let handle = try? FileHandle(forWritingTo: logURL) else {
            fileHandle = nil
            currentBytes = 0
            return
        }
        do {
            currentBytes = try handle.seekToEnd()
        } catch {
            currentBytes = 0
        }
        fileHandle = handle
    }

    private func rotateLocked() {
        try? fileHandle?.close()
        fileHandle = nil
        currentBytes = 0
        rotateFilesLocked()
        openLocked(rotateIfOversized: false)
    }

    private func rotateFilesLocked() {
        let fm = FileManager.default
        if fm.fileExists(atPath: backupURL.path) {
            try? fm.removeItem(at: backupURL)
        }
        if fm.fileExists(atPath: logURL.path) {
            try? fm.moveItem(at: logURL, to: backupURL)
            try? fm.setAttributes([.posixPermissions: 0o600], ofItemAtPath: backupURL.path)
        }
    }

    private func closeLocked() {
        closed = true
        try? fileHandle?.close()
        fileHandle = nil
    }
}
