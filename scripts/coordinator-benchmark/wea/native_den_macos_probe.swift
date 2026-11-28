import AppKit
import ApplicationServices
import CoreGraphics
import Foundation

guard CommandLine.arguments.count >= 3, let pid = pid_t(CommandLine.arguments[1]),
      let app = NSRunningApplication(processIdentifier: pid), AXIsProcessTrusted() else {
    exit(2)
}
let accessibility = AXUIElementCreateApplication(pid)

func attribute(_ element: AXUIElement, _ key: String) -> CFTypeRef? {
    var value: CFTypeRef?
    let status = AXUIElementCopyAttributeValue(element, key as CFString, &value)
    return status == .success ? value : nil
}

let windows = CGWindowListCopyWindowInfo([.optionAll], kCGNullWindowID) as? [[String: Any]] ?? []
let owned = windows.compactMap { row -> (Int, Double)? in
    guard row[kCGWindowOwnerPID as String] as? pid_t == pid,
          row[kCGWindowLayer as String] as? Int == 0,
          let bounds = row[kCGWindowBounds as String] as? [String: Double],
          let width = bounds["Width"], let height = bounds["Height"], width >= 100, height >= 100,
          let number = row[kCGWindowNumber as String] as? Int else { return nil }
    return (number, width * height)
}
let window = owned.max { $0.1 < $1.1 }?.0 ?? 0
let windowElements = attribute(accessibility, kAXWindowsAttribute) as? [AXUIElement] ?? []
let axWindows = windowElements.count

func label(_ element: AXUIElement) -> String {
    let fields = [kAXTitleAttribute, kAXDescriptionAttribute, kAXValueAttribute]
    return fields.compactMap { attribute(element, $0) as? String }
        .filter { !$0.isEmpty }.first ?? ""
}

func elements() -> [AXUIElement] {
    var queue = windowElements
    var index = 0
    while index < queue.count && index < 1400 {
        let node = queue[index]
        queue.append(contentsOf: attribute(node, kAXChildrenAttribute) as? [AXUIElement] ?? [])
        index += 1
    }
    return Array(queue.prefix(index))
}

func actions(_ element: AXUIElement) -> [String] {
    var names: CFArray?
    _ = AXUIElementCopyActionNames(element, &names)
    return names as? [String] ?? []
}
switch CommandLine.arguments[2] {
case "inspect":
    let focusedValue = attribute(accessibility, kAXFocusedUIElementAttribute)
    var focus = ""
    if let value = focusedValue, CFGetTypeID(value) == AXUIElementGetTypeID() {
        let focused = unsafeBitCast(value, to: AXUIElement.self)
        let keys = [kAXRoleAttribute, kAXTitleAttribute, kAXDescriptionAttribute, kAXIdentifierAttribute]
        focus = keys.compactMap { attribute(focused, $0) as? String }.joined(separator: " ")
        if let value = attribute(focused, kAXPositionAttribute), CFGetTypeID(value) == AXValueGetTypeID() {
            let axPosition = unsafeBitCast(value, to: AXValue.self)
            var position = CGPoint.zero
            if AXValueGetValue(axPosition, .cgPoint, &position) {
                focus += " x=\(position.x) y=\(position.y)"
            }
        }
    }
    let result: [String: Any] = ["pid": pid, "window": window, "axWindows": axWindows,
                                 "screenRecording": CGPreflightScreenCaptureAccess(), "focus": focus]
    print(String(decoding: try JSONSerialization.data(withJSONObject: result), as: UTF8.self))
case "list":
    let rows = elements().compactMap { element -> [String: String]? in
        let text = label(element)
        guard !text.isEmpty else { return nil }
        let role = attribute(element, kAXRoleAttribute) as? String ?? ""
        return ["role": role, "label": String(text.prefix(180)),
                "pressable": actions(element).contains(kAXPressAction as String) ? "yes" : "no"]
    }
    print(String(decoding: try JSONSerialization.data(withJSONObject: rows), as: UTF8.self))
case "press":
    guard CommandLine.arguments.count == 4, window > 0, axWindows > 0 else { exit(3) }
    let target = CommandLine.arguments[3]
    var candidates = elements().filter {
        label($0) == target && actions($0).contains(kAXPressAction as String)
    }
    if candidates.isEmpty {
        candidates = elements().filter {
            label($0).contains(target) && actions($0).contains(kAXPressAction as String)
        }
    }
    guard candidates.count == 1, let first = candidates.first else { exit(4) }
    guard AXUIElementPerformAction(first, kAXPressAction as CFString) == .success else { exit(5) }
    print(target)
case "tab":
    guard window > 0, axWindows > 0 else { exit(3) }
    _ = app.activate(options: [])
    for down in [true, false] {
        let event = CGEvent(keyboardEventSource: nil, virtualKey: 48, keyDown: down)
        event?.postToPid(pid)
    }
default:
    exit(2)
}
