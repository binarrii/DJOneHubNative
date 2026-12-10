#!/bin/bash
# 离线验证真实音频核心：不启动应用/模块，不申请麦克风，也不修改音频偏好。
set -euo pipefail
cd "$(dirname "$0")/.."
probe_dir=$(mktemp -d "${TMPDIR:-/tmp}/djonehub-audio-probe.XXXXXX")
trap 'rm -rf "$probe_dir"' EXIT
cat app/Sources/AudioBridge.swift > "$probe_dir/main.swift"
cat >> "$probe_dir/main.swift" <<'SWIFT'

extension AudioPipeline {
    static func probePCM() {
        let pcm = DeviceFormat(sampleRate: 8_000, channels: 1)
        let pipeline = AudioPipeline(moduleInput: pcm, moduleOutput: pcm, voice: pcm)
        for bits: UInt32 in [16, 32] {
            let format = DeviceFormat(sampleRate: 8_000, channels: 1, bits: bits)
            var encoded = Data()
            for sample: Float32 in [-2, -1, 0, 1, 2, .nan, .infinity, -.infinity] {
                pipeline.appendSample(sample, format: format, to: &encoded)
            }
            let bytes = Int(bits / 8)
            let values: [Int64] = encoded.withUnsafeBytes { raw in
                stride(from: 0, to: raw.count, by: bytes).map { offset in
                    bits == 16 ? Int64(raw.loadUnaligned(fromByteOffset: offset, as: Int16.self))
                               : Int64(raw.loadUnaligned(fromByteOffset: offset, as: Int32.self))
                }
            }
            let maximum = bits == 16 ? Int64(Int16.max) : Int64(Int32.max)
            precondition(values == [-maximum, -maximum, 0, maximum, maximum, 0, 0, 0],
                         "PCM 满幅、饱和或非有限样本转换错误：\(bits) bit")
        }

        // 输出设备可能使用一个交错双声道 AudioBuffer；每一帧都必须复制到左右声道。
        var samples: [Float32] = [1, -1]
        var output = [Int16](repeating: 123, count: 8)
        output.withUnsafeMutableBytes { bytes in
            var list = AudioBufferList(mNumberBuffers: 1, mBuffers: AudioBuffer(
                mNumberChannels: 2, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress))
            pipeline.writeSamples(&samples, format: DeviceFormat(sampleRate: 8_000, channels: 2), into: &list)
        }
        precondition(output == [32767, 32767, -32767, -32767, 0, 0, 0, 0], "交错输出或欠载静音错误")
        precondition(samples.isEmpty, "已播放样本未消费")
        print("PASS PCM: Int16/Int32 满幅、饱和、NaN/Inf、双声道输出与欠载静音")
    }
}

func probeResampler() {
    // 同一输入逐样本/不规则分块应与整块结果一致，覆盖降采样跨块越界后的相位。
    let input = (0..<9_601).map { Float32(sin(Double($0) * 0.03)) }
    for rates in [(48_000.0, 8_000.0), (8_000.0, 48_000.0), (44_100.0, 8_000.0)] {
        let whole = FloatResampler(inRate: rates.0, outRate: rates.1).process(input)
        let chunked = FloatResampler(inRate: rates.0, outRate: rates.1)
        var output: [Float32] = []
        var offset = 0
        let chunks = [1, 2, 7, 113, 1, 512, 3]
        var index = 0
        while offset < input.count {
            let end = min(input.count, offset + chunks[index % chunks.count])
            output.append(contentsOf: chunked.process(Array(input[offset..<end])))
            offset = end
            index += 1
        }
        precondition(abs(output.count - whole.count) <= 1, "分块后采样数量漂移")
        precondition(zip(output, whole).allSatisfy { abs($0 - $1) < 0.000_01 }, "分块后重采样相位漂移")
    }
    print("PASS resampler: 48k/8k 双向及 44.1k→8k 不规则分块连续性")
}

extension AudioBridge {
    static func probeVPIORouteEquivalenceAndModuleResolution() {
        let pcm8kMono = DeviceFormat(sampleRate: 8_000, channels: 1)
        let pcm16kMono = DeviceFormat(sampleRate: 16_000, channels: 1)
        let pcm48k1 = DeviceFormat(sampleRate: 48_000, channels: 1, bits: 32, isFloat: true, isNonInterleaved: true)
        let pcm48k2 = DeviceFormat(sampleRate: 48_000, channels: 2, bits: 32, isFloat: true, isNonInterleaved: true)
        let pcm48k3 = DeviceFormat(sampleRate: 48_000, channels: 3, bits: 32, isFloat: true, isNonInterleaved: true)
        let pcm48k6 = DeviceFormat(sampleRate: 48_000, channels: 6, bits: 32, isFloat: true, isNonInterleaved: true)

        let acBefore = Device(id: 10, uid: "usb-ac", name: "AC Interface", input: pcm8kMono, output: nil, isModule: true)
        let asBefore = Device(id: 11, uid: "usb-as", name: "AS Interface", input: nil, output: pcm8kMono, isModule: true)
        let micBefore = Device(id: 20, uid: "BuiltInMicrophoneDevice", name: "MacBook Pro Microphone", input: pcm48k1, output: nil, isModule: false)
        let spkBefore = Device(id: 21, uid: "BuiltInSpeakerDevice", name: "MacBook Pro Speakers", input: nil, output: pcm48k2, isModule: false)

        let baseline = Route(moduleInput: acBefore, moduleOutput: asBefore, microphone: micBefore, speaker: spkBefore)

        // 模拟 VoiceProcessingIO 启动后注入回声参考流：
        // 1) AS Interface 出现 8000Hz/1ch input；
        // 2) Microphone 从 1ch 变为 3ch；
        // 3) Speaker 出现 6ch input。
        let asDuringVPIO = Device(id: 11, uid: "usb-as", name: "AS Interface", input: pcm8kMono, output: pcm8kMono, isModule: true)
        let micDuringVPIO = Device(id: 20, uid: "BuiltInMicrophoneDevice", name: "MacBook Pro Microphone", input: pcm48k3, output: nil, isModule: false)
        let spkDuringVPIO = Device(id: 21, uid: "BuiltInSpeakerDevice", name: "MacBook Pro Speakers", input: pcm48k6, output: pcm48k2, isModule: false)
        let duringVPIO = Route(moduleInput: acBefore, moduleOutput: asDuringVPIO, microphone: micDuringVPIO, speaker: spkDuringVPIO)

        precondition(baseline.isEquivalent(to: duringVPIO), "VPIO 注入回声参考流与麦克风声道变化不应破坏路由等价性")
        precondition(duringVPIO.isEquivalent(to: baseline), "路由等价性必须对称")
        precondition(AudioBridge.routesEquivalent(baseline, duringVPIO), "Optional 路由等价性包装失败")
        precondition(AudioBridge.routesEquivalent(nil, nil), "nil 与 nil 应等价")
        precondition(!AudioBridge.routesEquivalent(baseline, nil), "非空路由与 nil 不应等价")

        // 真实变更必须被拒绝（触发重建）：
        let micChangedID = Device(id: 22, uid: "BuiltInMicrophoneDevice", name: "MacBook Pro Microphone", input: pcm48k1, output: nil, isModule: false)
        precondition(!baseline.isEquivalent(to: Route(moduleInput: acBefore, moduleOutput: asBefore, microphone: micChangedID, speaker: spkBefore)),
                     "麦克风 DeviceID 变更未被识别")
        let micChangedUID = Device(id: 20, uid: "usb-mic-other", name: "USB Mic", input: pcm48k1, output: nil, isModule: false)
        precondition(!baseline.isEquivalent(to: Route(moduleInput: acBefore, moduleOutput: asBefore, microphone: micChangedUID, speaker: spkBefore)),
                     "麦克风 UID 变更未被识别")
        let spkChangedID = Device(id: 29, uid: "BuiltInSpeakerDevice", name: "MacBook Pro Speakers", input: nil, output: pcm48k2, isModule: false)
        precondition(!baseline.isEquivalent(to: Route(moduleInput: acBefore, moduleOutput: asBefore, microphone: micBefore, speaker: spkChangedID)),
                     "扬声器 DeviceID 变更未被识别")
        let spkChangedUID = Device(id: 21, uid: "airpods-out", name: "AirPods", input: nil, output: pcm48k2, isModule: false)
        precondition(!baseline.isEquivalent(to: Route(moduleInput: acBefore, moduleOutput: asBefore, microphone: micBefore, speaker: spkChangedUID)),
                     "扬声器 UID 变更未被识别")
        let acFormatChanged = Device(id: 10, uid: "usb-ac", name: "AC Interface", input: pcm16kMono, output: nil, isModule: true)
        precondition(!baseline.isEquivalent(to: Route(moduleInput: acFormatChanged, moduleOutput: asBefore, microphone: micBefore, speaker: spkBefore)),
                     "模块输入格式变化未被识别")
        let asFormatChanged = Device(id: 11, uid: "usb-as", name: "AS Interface", input: pcm8kMono, output: pcm16kMono, isModule: true)
        precondition(!baseline.isEquivalent(to: Route(moduleInput: acBefore, moduleOutput: asFormatChanged, microphone: micBefore, speaker: spkBefore)),
                     "模块输出格式变化未被识别")
        let asReenumerated = Device(id: 99, uid: "usb-as", name: "AS Interface", input: nil, output: pcm8kMono, isModule: true)
        precondition(!baseline.isEquivalent(to: Route(moduleInput: acBefore, moduleOutput: asReenumerated, microphone: micBefore, speaker: spkBefore)),
                     "模块重新枚举 DeviceID 变化未被识别")

        // 模块设备解析：即使 AS Interface 排在前面且带有 VPIO 注入的 input，仍必须选中 AC Interface 作为 moduleInput
        let resolvedReversed = AudioBridge.resolveModuleDevices(from: [asDuringVPIO, acBefore])
        precondition(resolvedReversed.input?.uid == acBefore.uid && resolvedReversed.output?.uid == asDuringVPIO.uid,
                     "存在 VPIO 回声参考流时模块设备解析错选")

        // 若 AC Interface 断开，绝不能把带有 VPIO input 的 AS Interface 误选为 moduleInput
        let resolvedWithoutAC = AudioBridge.resolveModuleDevices(from: [asDuringVPIO])
        precondition(resolvedWithoutAC.input == nil && resolvedWithoutAC.output?.uid == asDuringVPIO.uid,
                     "AC Interface 缺失时误将 AS Interface 选为模块输入")

        // 单全双工模块设备仍应兼容
        let fullDuplexModule = Device(id: 30, uid: "quectel-uac", name: "Quectel USB Audio", input: pcm8kMono, output: pcm8kMono, isModule: true)
        let resolvedFullDuplex = AudioBridge.resolveModuleDevices(from: [fullDuplexModule])
        precondition(resolvedFullDuplex.input?.uid == fullDuplexModule.uid && resolvedFullDuplex.output?.uid == fullDuplexModule.uid,
                     "单全双工模块设备兼容失败")

        // AudioPipeline 全零与非零样本信号追踪
        let pipeline = AudioPipeline(moduleInput: pcm8kMono, moduleOutput: pcm8kMono, voice: pcm48k1)
        var silentInt16 = [Int16](repeating: 0, count: 16)
        silentInt16.withUnsafeMutableBytes { bytes in
            var list = AudioBufferList(mNumberBuffers: 1, mBuffers: AudioBuffer(
                mNumberChannels: 1, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress))
            pipeline.moduleIO(input: &list, output: nil, capture: true, playback: false)
        }
        var silentFloat = [Float32](repeating: 0, count: 16)
        silentFloat.withUnsafeMutableBytes { bytes in
            var list = AudioBufferList(mNumberBuffers: 1, mBuffers: AudioBuffer(
                mNumberChannels: 1, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress))
            pipeline.captureMicrophone(&list)
        }
        let silentAct = pipeline.signalActivity()
        precondition(silentAct.moduleInputCallbacks == 1 && !silentAct.moduleInputNonZero &&
                     silentAct.microphoneCallbacks == 1 && !silentAct.microphoneNonZero,
                     "全零样本活动检测错误")

        var liveFloat: [Float32] = [0, 0, 0.25, 0]
        liveFloat.withUnsafeMutableBytes { bytes in
            var list = AudioBufferList(mNumberBuffers: 1, mBuffers: AudioBuffer(
                mNumberChannels: 1, mDataByteSize: UInt32(bytes.count), mData: bytes.baseAddress))
            pipeline.captureMicrophone(&list)
        }
        let liveAct = pipeline.signalActivity()
        precondition(liveAct.microphoneNonZero && !liveAct.moduleInputNonZero,
                     "非零麦克风样本活动检测错误")

        // 纯输出设备即使在 VPIO 期间被注入回声参考 input 流，也不能被视为宿主麦克风
        let hdmiDisplay = Device(id: 40, uid: "hdmi-disp", name: "LG HDR 4K", input: pcm48k2, output: pcm48k2, isModule: false, transportType: kAudioDeviceTransportTypeHDMI)
        let dpDisplay = Device(id: 41, uid: "dp-disp", name: "Dell U2723QE", input: pcm48k2, output: pcm48k2, isModule: false, transportType: kAudioDeviceTransportTypeDisplayPort)
        let usbHeadset = Device(id: 42, uid: "usb-headset", name: "USB Headset", input: pcm48k1, output: pcm48k2, isModule: false, transportType: kAudioDeviceTransportTypeUSB)
        precondition(spkDuringVPIO.isIntrinsicPureOutput, "BuiltInSpeakerDevice 未识别为纯输出设备")
        precondition(hdmiDisplay.isIntrinsicPureOutput, "HDMI 设备未识别为纯输出设备")
        precondition(dpDisplay.isIntrinsicPureOutput, "DisplayPort 设备未识别为纯输出设备")
        precondition(!micDuringVPIO.isIntrinsicPureOutput, "BuiltInMicrophoneDevice 被误判为纯输出设备")
        precondition(!usbHeadset.isIntrinsicPureOutput, "USB 耳机麦克风被误判为纯输出设备")

        print("PASS VPIO route equivalence & module resolution: 忽略回声参考流、识别真实变更、隔离 AC/AS 与静音追踪")
    }

    func prepareStopProbe() {
        controlQueue.async {
            // 模拟排队中的音频生命周期操作，不创建引擎或访问麦克风。
            Thread.sleep(forTimeInterval: 0.1)
            self.wantsAudio = true
            self.state.phase = .connecting
            let work = DispatchWorkItem { fatalError("stop 未取消待执行的重建") }
            self.reconfigureWork = work
            self.controlQueue.asyncAfter(deadline: .now() + .milliseconds(200), execute: work)
        }
    }

    func verifyStoppedForProbe() async {
        await withCheckedContinuation { continuation in
            controlQueue.async {
                precondition(!self.wantsAudio && self.engine == nil && self.registrations.isEmpty,
                             "stop 返回时仍有活跃管线")
                precondition(self.reconfigureWork == nil && self.state.phase == .idle,
                             "stop 返回时仍有待执行的重建")
                continuation.resume()
            }
        }
    }
}

AudioPipeline.probePCM()
probeResampler()
AudioBridge.probeVPIORouteEquivalenceAndModuleResolution()
let bridge = AudioBridge.shared
var receivedCatalog = false
bridge.observe { state in
    guard !receivedCatalog else { return }
    receivedCatalog = true
    print("PASS device catalog: 只读枚举输入 \(state.inputs.count) 个、输出 \(state.outputs.count) 个；未申请麦克风或改动默认设备")
    Task {
        let started = Date()
        bridge.prepareStopProbe()
        await bridge.stop()
        precondition(Date().timeIntervalSince(started) >= 0.08, "stop 未等待控制队列中的生命周期操作")
        await bridge.verifyStoppedForProbe()
        try? await Task.sleep(nanoseconds: 350_000_000)
        print("PASS stop: 等待主机清理完成，取消过期待执行重建")
        exit(0)
    }
}
DispatchQueue.main.asyncAfter(deadline: .now() + .seconds(10)) {
    fatalError("音频核心验证超时")
}
RunLoop.main.run()
SWIFT
xcrun swiftc -swift-version 5 -target "$(uname -m)-apple-macos13.0" "$probe_dir/main.swift" -o "$probe_dir/probe"
"$probe_dir/probe"
