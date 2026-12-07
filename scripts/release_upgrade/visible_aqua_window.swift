import AppKit
import CoreGraphics
import Foundation

// Report only an on-screen layer-zero window of the exact installed app bundle.
let bundle = URL(fileURLWithPath: CommandLine.arguments[1]).standardizedFileURL.path
let deadline = Date().addingTimeInterval(100)
while Date() < deadline {
    if let app = NSWorkspace.shared.runningApplications.first(where: {
        $0.bundleURL?.standardizedFileURL.path == bundle && !$0.isTerminated
    }), let windows = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements], kCGNullWindowID)
        as? [[String: Any]] {
        for window in windows {
            guard (window[kCGWindowOwnerPID as String] as? NSNumber)?.int32Value == app.processIdentifier,
                  (window[kCGWindowLayer as String] as? NSNumber)?.intValue == 0,
                  let alpha = window[kCGWindowAlpha as String] as? NSNumber, alpha.doubleValue > 0,
                  let bounds = window[kCGWindowBounds as String] as? [String: NSNumber],
                  let width = bounds["Width"], let height = bounds["Height"],
                  width.doubleValue > 1, height.doubleValue > 1 else { continue }
            print(Date().timeIntervalSince1970)
            exit(0)
        }
    }
    RunLoop.current.run(until: Date().addingTimeInterval(0.1))
}
