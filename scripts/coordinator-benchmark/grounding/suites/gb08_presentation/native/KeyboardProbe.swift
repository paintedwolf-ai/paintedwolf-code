import AppKit
import ApplicationServices
import CoreGraphics
import ImageIO
import ScreenCaptureKit
import UniformTypeIdentifiers

private struct Focus: Codable, Equatable {
    let role: String
    let name: String
}

private enum Key: String, Decodable {
    case tab = "Tab", shiftTab = "Shift+Tab", enter = "Return", escape = "Escape"
    case space = "Space", up = "ArrowUp", down = "ArrowDown", left = "ArrowLeft", right = "ArrowRight"

    var code: CGKeyCode {
        switch self {
        case .tab, .shiftTab: 48
        case .enter: 36
        case .escape: 53
        case .space: 49
        case .up: 126
        case .down: 125
        case .left: 123
        case .right: 124
        }
    }

    var movesFocus: Bool {
        self != .enter && self != .escape && self != .space
    }
}

private struct KeyStep: Decodable {
    let key: Key
    let requireFocus: Focus?
    let untilFocus: Focus?
    let maxPresses: Int?

    var presses: Int { maxPresses ?? 1 }
}

private struct KeyStepReceipt: Encodable {
    let key: String
    let presses: Int
    let before: Focus?
    let after: Focus?
}

private struct Receipt: Encodable {
    let appPath: String
    let bundleIdentifier: String
    let appPID: Int32
    let windowID: UInt32
    let windowTitle: String
    let key: String
    let before: Focus?
    let after: Focus?
    let steps: [KeyStepReceipt]?
}

private func failure(_ detail: String) -> NSError {
    NSError(domain: "GroundingKeyboardProbe", code: 1, userInfo: [NSLocalizedDescriptionKey: detail])
}

private func axValue(_ element: AXUIElement, _ attribute: String) -> CFTypeRef? {
    var value: CFTypeRef?
    return AXUIElementCopyAttributeValue(element, attribute as CFString, &value) == .success ? value : nil
}

private func focus(_ owner: AXUIElement) -> Focus? {
    guard let value = axValue(owner, kAXFocusedUIElementAttribute), CFGetTypeID(value) == AXUIElementGetTypeID() else {
        return nil
    }
    let element = unsafeBitCast(value, to: AXUIElement.self)
    guard let role = axValue(element, kAXRoleAttribute) as? String,
          ["AXRadioButton", "AXButton", "AXCheckBox", "AXLink", "AXTextField"].contains(role) else {
        return nil
    }
    let name = [kAXTitleAttribute, kAXDescriptionAttribute, kAXValueAttribute]
        .compactMap { axValue(element, $0) as? String }
        .first { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    return name.map { Focus(role: role, name: $0) }
}

@MainActor
private func press(_ key: Key, on pid: pid_t) throws {
    let workspace = NSWorkspace.shared
    guard workspace.frontmostApplication?.processIdentifier == pid else {
        throw failure("The owned Den window lost frontmost focus.")
    }
    guard let down = CGEvent(keyboardEventSource: nil, virtualKey: key.code, keyDown: true),
          let up = CGEvent(keyboardEventSource: nil, virtualKey: key.code, keyDown: false) else {
        throw failure("Could not allocate keyboard events for \(key.rawValue).")
    }
    if key == .shiftTab {
        down.flags = .maskShift
        up.flags = .maskShift
    }
    down.postToPid(pid)
    up.postToPid(pid)
}

private func steps(from path: String) throws -> [KeyStep] {
    let url = URL(fileURLWithPath: path)
    let size = try url.resourceValues(forKeys: [.fileSizeKey]).fileSize ?? 0
    guard (1...32_768).contains(size) else {
        throw failure("The sequence must be between 1 and 32,768 bytes.")
    }
    let data = try Data(contentsOf: url, options: .mappedIfSafe)
    guard data.count <= 32_768 else { throw failure("The sequence exceeded its byte limit.") }
    let steps = try JSONDecoder().decode([KeyStep].self, from: data)
    guard !steps.isEmpty, steps.count <= 64 else {
        throw failure("The sequence must contain between 1 and 64 steps.")
    }
    for step in steps {
        guard (1...24).contains(step.presses),
              step.untilFocus != nil || step.presses == 1,
              step.untilFocus == nil || step.key.movesFocus else {
            throw failure("Only navigation can seek a focus target, with at most 24 presses.")
        }
    }
    guard steps.reduce(0, { $0 + $1.presses }) <= 64 else {
        throw failure("The sequence exceeds its 64-key limit.")
    }
    return steps
}

@MainActor
private func runSteps(_ steps: [KeyStep], owner: AXUIElement, pid: pid_t) async throws -> [KeyStepReceipt] {
    var receipts: [KeyStepReceipt] = []
    for (index, step) in steps.enumerated() {
        let before = focus(owner)
        if let required = step.requireFocus, before != required {
            throw failure("Step \(index + 1) did not start on the required focus.")
        }
        var after = before
        var pressed = 0
        for _ in 0..<step.presses {
            if let target = step.untilFocus, after == target { break }
            try press(step.key, on: pid)
            pressed += 1
            try await Task.sleep(for: .milliseconds(100))
            after = focus(owner)
        }
        if let target = step.untilFocus, after != target {
            throw failure("Step \(index + 1) did not reach the required focus.")
        }
        receipts.append(KeyStepReceipt(key: step.key.rawValue, presses: pressed, before: before, after: after))
    }
    return receipts
}

@MainActor
private func ownedWindow(_ pid: pid_t) async throws -> SCWindow {
    let windows = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true).windows
    let matching = windows.filter { $0.owningApplication?.processID == pid && $0.title == "Painted Wolf Code" }
    guard matching.count == 1, let window = matching.first else {
        throw failure("Could not uniquely identify the owned visible Den window for its screenshot.")
    }
    return window
}

@MainActor
private func run(_ arguments: [String]) async throws {
    if arguments.count == 2, arguments[0] == "--status" {
        let report = ["accessibility": AXIsProcessTrusted(), "screenRecording": CGPreflightScreenCaptureAccess()]
        let path = URL(fileURLWithPath: arguments[1])
        try JSONEncoder().encode(report).write(to: path, options: .atomic)
        return
    }
    if arguments == ["--request-permissions"] {
        let options = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
        _ = AXIsProcessTrustedWithOptions(options)
        _ = CGRequestScreenCaptureAccess()
        return
    }
    guard (3...4).contains(arguments.count),
          let pid = Int32(arguments[0]), pid > 1,
          let den = NSRunningApplication(processIdentifier: pid),
          let denURL = den.bundleURL,
          let bundleIdentifier = den.bundleIdentifier else {
        throw failure("Pass the owned Den PID, expected .app path, and owned evidence directory.")
    }
    let expected = URL(fileURLWithPath: arguments[1]).resolvingSymlinksInPath().standardizedFileURL
    guard denURL.resolvingSymlinksInPath().standardizedFileURL == expected else {
        throw failure("The requested PID does not own the expected Den app.")
    }
    guard AXIsProcessTrusted(), CGPreflightScreenCaptureAccess() else {
        throw failure("The GUI-launched test helper needs Accessibility and Screen Recording permission.")
    }
    let directory = URL(fileURLWithPath: arguments[2], isDirectory: true)
    let owner = AXUIElementCreateApplication(pid)
    _ = den.activate()
    let sequence = arguments.count == 4 ? try steps(from: arguments[3]) : nil
    let deadline = ContinuousClock.now + .seconds(30)
    var before: Focus?
    while ContinuousClock.now < deadline {
        if NSWorkspace.shared.frontmostApplication?.processIdentifier == pid {
            before = focus(owner)
            if sequence != nil || before != nil { break }
            try press(.tab, on: pid)
        }
        try await Task.sleep(for: .milliseconds(350))
    }
    guard NSWorkspace.shared.frontmostApplication?.processIdentifier == pid else {
        throw failure("The owned Den window did not become frontmost.")
    }
    if sequence == nil, before == nil {
        throw failure("No named accessible control gained focus in Den.")
    }
    var after: Focus?
    var stepReceipts: [KeyStepReceipt]?
    let window: SCWindow
    if let sequence {
        let initialWindow = try await ownedWindow(pid)
        stepReceipts = try await runSteps(sequence, owner: owner, pid: pid)
        after = stepReceipts?.last?.after
        window = try await ownedWindow(pid)
        guard window.windowID == initialWindow.windowID else {
            throw failure("The owned Den window changed during the key sequence.")
        }
    } else {
        try press(.tab, on: pid)
        for _ in 0..<30 {
            try await Task.sleep(for: .milliseconds(100))
            if let current = focus(owner), current != before {
                after = current
                break
            }
        }
        guard after != nil else {
            throw failure("One targeted Tab did not move focus to a different named control.")
        }
        window = try await ownedWindow(pid)
    }
    guard let title = window.title else { throw failure("The owned Den window lacks its title.") }
    let filter = SCContentFilter(desktopIndependentWindow: window)
    let config = SCStreamConfiguration()
    config.width = Int(window.frame.width * CGFloat(filter.pointPixelScale))
    config.height = Int(window.frame.height * CGFloat(filter.pointPixelScale))
    let image = try await SCScreenshotManager.captureImage(contentFilter: filter, configuration: config)
    let screenshot = directory.appendingPathComponent("native-den-macos.png")
    guard let destination = CGImageDestinationCreateWithURL(screenshot as CFURL, UTType.png.identifier as CFString, 1, nil) else {
        throw failure("Could not open the owned screenshot output.")
    }
    CGImageDestinationAddImage(destination, image, nil)
    guard CGImageDestinationFinalize(destination) else { throw failure("Screenshot write failed.") }
    let receipt = Receipt(appPath: expected.path, bundleIdentifier: bundleIdentifier, appPID: pid,
                          windowID: window.windowID, windowTitle: title,
                          key: sequence == nil ? "Tab" : "Sequence", before: before, after: after,
                          steps: stepReceipts)
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
    try encoder.encode(receipt).write(to: directory.appendingPathComponent("native-keyboard-result.json"), options: .atomic)
}

@main
struct KeyboardProbe {
    @MainActor
    static func main() {
        let arguments = Array(CommandLine.arguments.dropFirst())
        if arguments.count == 2, arguments[0] == "--validate-sequence" {
            do {
                let sequence = try steps(from: arguments[1])
                print(sequence.count)
                exit(EXIT_SUCCESS)
            } catch {
                FileHandle.standardError.write(Data((error.localizedDescription + "\n").utf8))
                exit(EXIT_FAILURE)
            }
        }
        let app = NSApplication.shared
        app.setActivationPolicy(arguments == ["--request-permissions"] ? .accessory : .prohibited)
        Task { @MainActor in
            do {
                try await run(arguments)
                exit(EXIT_SUCCESS)
            } catch {
                let message = error.localizedDescription + "\n"
                if (3...4).contains(arguments.count) {
                    let directory = URL(fileURLWithPath: arguments[2], isDirectory: true)
                    try? message.write(to: directory.appendingPathComponent("native-keyboard-error.log"),
                                       atomically: true, encoding: .utf8)
                }
                FileHandle.standardError.write(Data(message.utf8))
                exit(EXIT_FAILURE)
            }
        }
        app.run()
    }
}
