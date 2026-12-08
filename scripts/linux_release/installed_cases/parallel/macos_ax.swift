// Accessibility primitives for one owned macOS app process, used by the
// parallel GUI workload's macOS reference backend.
//   macos_ax snapshot PID          -> JSON array of visible [role, label] pairs
//   macos_ax within PID LABEL      -> JSON array of labels inside the first element with that label
//   macos_ax press PID ROLE LABEL  -> AXPress the first matching element
//   macos_ax fill PID ROLE LABEL TEXT -> focus the field and replace its value
import AppKit
import ApplicationServices
import Foundation

func attribute(_ element: AXUIElement, _ name: String) -> AnyObject? {
    var value: AnyObject?
    return AXUIElementCopyAttributeValue(element, name as CFString, &value) == .success ? value : nil
}

func text(_ element: AXUIElement, _ name: String) -> String {
    (attribute(element, name) as? String)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
}

func label(_ element: AXUIElement) -> String {
    for name in [kAXTitleAttribute, kAXDescriptionAttribute, kAXValueAttribute] {
        let value = text(element, name as String)
        if !value.isEmpty { return value }
    }
    return ""
}

func walk(_ element: AXUIElement, _ depth: Int, _ visit: (AXUIElement, String, String) -> Bool) -> Bool {
    if depth > 80 { return false }
    let role = text(element, kAXRoleAttribute as String)
    if visit(element, role, label(element)) { return true }
    for child in (attribute(element, kAXChildrenAttribute as String) as? [AXUIElement]) ?? [] {
        if walk(child, depth + 1, visit) { return true }
    }
    return false
}

func windows(_ pid: pid_t) -> [AXUIElement] {
    (attribute(AXUIElementCreateApplication(pid), kAXWindowsAttribute as String) as? [AXUIElement]) ?? []
}

func find(_ pid: pid_t, _ role: String, _ wanted: String) -> AXUIElement? {
    var found: AXUIElement?
    for window in windows(pid) where found == nil {
        _ = walk(window, 0) { element, elementRole, elementLabel in
            if elementRole == role && (elementLabel == wanted || text(element, kAXDescriptionAttribute as String) == wanted) {
                found = element
                return true
            }
            return false
        }
    }
    return found
}

func fail(_ message: String) -> Never {
    FileHandle.standardError.write((message + "\n").data(using: .utf8)!)
    exit(2)
}

let arguments = CommandLine.arguments
guard arguments.count >= 3, let pid = pid_t(arguments[2]) else { fail("usage: macos_ax snapshot|within|press|fill PID ...") }
guard AXIsProcessTrusted() else { fail("accessibility access is not granted") }

switch arguments[1] {
case "snapshot":
    var rows: [[String]] = []
    for window in windows(pid) {
        _ = walk(window, 0) { _, role, elementLabel in
            if !elementLabel.isEmpty { rows.append([role, elementLabel]) }
            return false
        }
    }
    let data = try! JSONSerialization.data(withJSONObject: rows)
    FileHandle.standardOutput.write(data)
case "within" where arguments.count == 4:
    var container: AXUIElement?
    for window in windows(pid) where container == nil {
        _ = walk(window, 0) { element, _, elementLabel in
            if elementLabel == arguments[3] { container = element; return true }
            return false
        }
    }
    var labels: [String] = []
    if let container {
        for child in (attribute(container, kAXChildrenAttribute as String) as? [AXUIElement]) ?? [] {
            _ = walk(child, 0) { _, _, elementLabel in
                if !elementLabel.isEmpty { labels.append(elementLabel) }
                return false
            }
        }
    }
    FileHandle.standardOutput.write(try! JSONSerialization.data(withJSONObject: labels))
case "press" where arguments.count == 5:
    guard let element = find(pid, arguments[3], arguments[4]) else { fail("not found") }
    guard AXUIElementPerformAction(element, kAXPressAction as CFString) == .success else { fail("press refused") }
case "fill" where arguments.count == 6:
    guard let element = find(pid, arguments[3], arguments[4]) else { fail("not found") }
    NSRunningApplication(processIdentifier: pid)?.activate()
    AXUIElementSetAttributeValue(element, kAXFocusedAttribute as CFString, kCFBooleanTrue)
    Thread.sleep(forTimeInterval: 0.2)
    guard AXUIElementSetAttributeValue(element, kAXValueAttribute as CFString, arguments[5] as CFString) == .success else { fail("value refused") }
default:
    fail("unknown command")
}
