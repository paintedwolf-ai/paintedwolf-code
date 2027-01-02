# Native app evidence

Native desktop and mobile GUI applications cannot be grounded through host-level desktop screen recording tools (such as macOS `screencapture`, Linux `scrot`, or `xwd`), because external capture requires ambient OS permissions, captures desktop clutter, and depends on window focus.

Instead, native apps provide grounded visual receipts through **in-process headless self-snapshotting** triggered by the standard environment variable `APP_SNAPSHOT`.

---

## Universal snapshot contract

* **Trigger**: Read `APP_SNAPSHOT` from the environment of the process.
* **Optional controls**:
  * `APP_SNAPSHOT_SCALE`: Display scale factor (default: `2.0` for retina quality).
  * `APP_SNAPSHOT_VIEW`: Optional view, route, or screen identifier.
* **Behavior**:
  1. Boot the application in headless mode (do not activate foreground window).
  2. Instantiate the target view hierarchy, optionally seeding test/mock state.
  3. Render the view offscreen to a PNG bitmap.
  4. Write the PNG bytes to the path specified in `APP_SNAPSHOT`.
  5. Terminate the process immediately with exit code 0.

---

## Framework implementations

### 1. Swift & SwiftUI (macOS 13+)

Host the SwiftUI root view inside an offscreen `NSWindow` via `NSHostingView` and capture with `cacheDisplay` after layout. Do not use `ImageRenderer` for full screens: it cannot draw AppKit-backed controls (`List`, `Button`, `HSplitView`, `NavigationSplitView`, `TabView`, or `NSViewRepresentable`) and replaces them with placeholder symbols.

In your `App` or `NSApplicationDelegate`:

```swift
final class AppDelegate: NSObject, NSApplicationDelegate {
    func applicationDidFinishLaunching(_ notification: Notification) {
        if let out = ProcessInfo.processInfo.environment["APP_SNAPSHOT"] {
            let scale = CGFloat(Double(ProcessInfo.processInfo.environment["APP_SNAPSHOT_SCALE"] ?? "2.0") ?? 2.0)
            let viewName = ProcessInfo.processInfo.environment["APP_SNAPSHOT_VIEW"] ?? "main"
            let size = NSSize(width: 1024, height: 768)
            let hosting = NSHostingView(rootView: ContentView(initialView: viewName).frame(width: size.width, height: size.height))
            hosting.frame = NSRect(origin: .zero, size: size)

            let window = NSWindow(contentRect: NSRect(origin: .zero, size: size), styleMask: [.titled], backing: .buffered, defer: false)
            window.contentView = hosting
            window.appearance = NSAppearance(named: .aqua)
            window.orderBack(nil)
            hosting.layoutSubtreeIfNeeded()
            hosting.displayIfNeeded()

            DispatchQueue.main.asyncAfter(deadline: .now() + 0.1) {
                hosting.layoutSubtreeIfNeeded()
                hosting.displayIfNeeded()
                if let rep = NSBitmapImageRep(
                    bitmapDataPlanes: nil,
                    pixelsWide: Int(size.width * scale),
                    pixelsHigh: Int(size.height * scale),
                    bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
                    colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0
                ) {
                    rep.size = size
                    hosting.cacheDisplay(in: hosting.bounds, to: rep)
                    if let png = rep.representation(using: .png, properties: [:]) {
                        try? png.write(to: URL(fileURLWithPath: out))
                    }
                }
                NSApp.terminate(nil)
            }
            return
        }
        NSApp.setActivationPolicy(.regular)
        NSApp.activate(ignoringOtherApps: true)
    }
}
```

### 2. AppKit (macOS NSView)

For pure `NSView` hierarchies, attach the view to an offscreen `NSWindow` and run layout before capturing so controls (`NSTableView`, `NSSplitView`, `NSTextField`) draw their content:

```swift
if let out = ProcessInfo.processInfo.environment["APP_SNAPSHOT"] {
    let viewName = ProcessInfo.processInfo.environment["APP_SNAPSHOT_VIEW"] ?? "main"
    let size = NSSize(width: 1024, height: 768)
    let targetView = MyRootView(frame: NSRect(origin: .zero, size: size), initialView: viewName)
    let window = NSWindow(contentRect: NSRect(origin: .zero, size: size), styleMask: [.titled], backing: .buffered, defer: false)
    window.contentView = targetView
    window.appearance = NSAppearance(named: .aqua)
    window.orderBack(nil)
    targetView.layoutSubtreeIfNeeded()
    targetView.displayIfNeeded()

    if let rep = targetView.bitmapImageRepForCachingDisplay(in: targetView.bounds) {
        targetView.cacheDisplay(in: targetView.bounds, to: rep)
        if let png = rep.representation(using: .png, properties: [:]) {
            try? png.write(to: URL(fileURLWithPath: out))
        }
    }
    exit(0)
}
```

### 3. Flutter

```dart
void main() async {
  WidgetsFlutterBinding.ensureInitialized();
  final snapshotPath = Platform.environment['APP_SNAPSHOT'];
  if (snapshotPath != null) {
    final boundary = GlobalKey();
    runApp(RepaintBoundary(key: boundary, child: const MyApp()));
    WidgetsBinding.instance.addPostFrameCallback((_) async {
      final image = await boundary.toImage(pixelRatio: 2.0);
      final byteData = await image.toByteData(format: ImageByteFormat.png);
      if (byteData != null) {
        await File(snapshotPath).writeAsBytes(byteData.buffer.asUint8List());
      }
      exit(0);
    });
    return;
  }
  runApp(const MyApp());
}
```

### 4. Qt / C++

```cpp
int main(int argc, char *argv[]) {
    QApplication app(argc, argv);
    const QByteArray snapshotPath = qgetenv("APP_SNAPSHOT");
    if (!snapshotPath.isEmpty()) {
        MainWindow window;
        window.resize(1024, 768);
        QPixmap pixmap = window.grab();
        pixmap.save(QString::fromUtf8(snapshotPath), "PNG");
        return 0;
    }
    MainWindow window;
    window.show();
    return app.exec();
}
```

---

## Execution options

{% if profile_command_external_exec %}1. **One-shot via `command`** (capture one picture per main view by passing `view`, which sets `APP_SNAPSHOT_VIEW`):
   ```json
   {
     "name": "command",
     "args": {
       "command": "build/MyApp.app/Contents/MacOS/MyApp",
       "snapshot_capture": {
         "view": "main",
         "caption": "Main window layout"
       }
     }
   }
   ```
   Repeat with another `view` name (for example `"settings"` or `"detail"`) to capture each main view. The host injects `APP_SNAPSHOT` and `APP_SNAPSHOT_VIEW`, runs the command, and attaches the image once the program has exited with status 0. A program that does not exit by itself returns a running result without an image.

2. **Standalone run + `view_image`**:
   ```bash
   APP_SNAPSHOT=build/preview.png build/MyApp.app/Contents/MacOS/MyApp
   ```
   followed by:
   ```json
   {
     "name": "view_image",
     "args": {
       "path": "build/preview.png"
     }
   }
   ```{% else %}On a read-only surface without external command execution, inspect a pre-generated `APP_SNAPSHOT` PNG directly with `view_image` (`{"path": "build/preview.png"}`); launching the native binary requires external command execution.{% endif %}
