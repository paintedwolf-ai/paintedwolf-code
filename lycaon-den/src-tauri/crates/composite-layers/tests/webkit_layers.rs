#[cfg(target_os = "macos")]
mod native {
    use std::cell::RefCell;
    use std::rc::Rc;
    use std::time::{Duration, Instant};

    use block2::RcBlock;
    use composite_layers::{rotation_at, PageRect, SpinnerRotation};
    use objc2::rc::{autoreleasepool, Retained};
    use objc2::runtime::AnyObject;
    use objc2::{msg_send, MainThreadMarker, MainThreadOnly};
    use objc2_app_kit::{
        NSApplication, NSApplicationActivationPolicy, NSBackingStoreType, NSEventMask, NSWindow,
        NSWindowStyleMask,
    };
    use objc2_foundation::{NSDate, NSDefaultRunLoopMode, NSError, NSPoint, NSRect, NSSize, NSString};
    use objc2_quartz_core::CALayer;
    use objc2_web_kit::{WKWebView, WKWebViewConfiguration};

    /// Not a multiple of the 0.75 s turn, so a running rotation presents a new angle each sample.
    const SAMPLE: Duration = Duration::from_millis(275);
    const SAMPLES: usize = 12;

    struct Page {
        app: Retained<NSApplication>,
        _window: Retained<NSWindow>,
        web: Retained<WKWebView>,
    }

    pub(super) fn run() {
        let mtm = MainThreadMarker::new().expect("web view tests run on the main thread");
        autoreleasepool(|_| {
            let page = open(mtm);
            page.load(&generated_spinners());
            // A locked screen or covered window hides the page, and WebKit then composites no animation.
            assert_eq!(page.eval("document.visibilityState"), "visible", "the test window must be on screen");
            let rects = page.spinner_rects();
            if rects.iter().any(|rect| rotation_at(&page.web, *rect, None) == SpinnerRotation::OutOfProcess) {
                let virtual_machine = composite_layers::virtual_machine().expect("read kern.hv_vmm_present");
                assert!(virtual_machine, "WebKit composited out of process on physical hardware");
                skip_on_virtual_machine();
                return;
            }
            each_spinner_rotates_at_its_page_rect(&page);
            a_natively_removed_animation_leaves_no_rotation_at_its_rect(&page);
            println!("webkit layer checks: 2 passed");
        });
    }

    fn skip_on_virtual_machine() {
        println!("SKIP: this virtual machine's WebKit composites in its web content process, so there are no layers to read");
        if std::env::var("GITHUB_ACTIONS").as_deref() == Ok("true") {
            println!("::notice title=WebKit composited layers::Skipped: this virtual machine's WebKit composites in its web content process");
            if let Ok(summary) = std::env::var("GITHUB_STEP_SUMMARY") {
                use std::io::Write;
                if let Ok(mut file) = std::fs::OpenOptions::new().append(true).create(true).open(summary) {
                    let _ = writeln!(
                        file,
                        "\n### WebKit composited layers\n\nThe reader compiled and the host check completed. Its web view checks were **skipped** because this virtual machine composites in the web content process. Run `./task den:test:rust` on a physical Mac to verify them."
                    );
                }
            }
        }
    }

    /// Spinner boxes spread over the page, then scrolled, so page coordinates are
    /// checked away from the origin and through a document scroll.
    fn generated_spinners() -> Vec<(u32, u32, u32)> {
        (0..6u32).map(|i| (17 + i * 97 % 640, 23 + i * 131 % 900, 10 + 2 * (i % 4))).collect()
    }

    fn each_spinner_rotates_at_its_page_rect(page: &Page) {
        let rects = page.spinner_rects();
        let mut previous: Vec<Option<f64>> = vec![None; rects.len()];
        for sample in 0..SAMPLES {
            for (index, rect) in page.spinner_rects().into_iter().enumerate() {
                let rotation = rotation_at(&page.web, rect, previous[index]);
                let degrees = match (rotation, previous[index]) {
                    (SpinnerRotation::First { degrees }, None) => degrees,
                    (SpinnerRotation::Advanced { degrees }, Some(_)) => degrees,
                    _ => panic!("sample {sample}: spinner {index} at {rect:?} after {:?}: {rotation:?}", previous[index]),
                };
                previous[index] = Some(degrees);
            }
            page.spin(SAMPLE);
        }
    }

    fn a_natively_removed_animation_leaves_no_rotation_at_its_rect(page: &Page) {
        let rects = page.spinner_rects();
        let before: Vec<_> = rects.iter().map(|rect| rotation_at(&page.web, *rect, None)).collect();
        let removed = remove_all_animations(&page.web.layer().expect("web view layer"));
        assert!(removed >= rects.len(), "removed animations from {removed} layers");

        for (rect, before) in rects.iter().zip(before) {
            let previous = match before {
                SpinnerRotation::First { degrees } => Some(degrees),
                other => panic!("spinner at {rect:?} before removal: {other:?}"),
            };
            assert_eq!(rotation_at(&page.web, *rect, previous), SpinnerRotation::Missing, "at {rect:?}");
        }
        assert_eq!(page.eval("String(document.getElementById('s0').getAnimations()[0].playState)"), "running");
    }

    /// Drops every animation in the tree, as Core Animation would if it lost them,
    /// and returns how many layers carried one.
    fn remove_all_animations(layer: &CALayer) -> usize {
        let mut removed = 0;
        if layer.animationKeys().is_some_and(|keys| keys.count() > 0) {
            layer.removeAllAnimations();
            removed += 1;
        }
        // SAFETY: the sublayer array holds CALayer instances.
        let sublayers: Option<Retained<_>> = unsafe { layer.sublayers() };
        for sublayer in sublayers.iter().flat_map(|array| array.iter()) {
            removed += remove_all_animations(&sublayer);
        }
        removed
    }

    fn open(mtm: MainThreadMarker) -> Page {
        let app = NSApplication::sharedApplication(mtm);
        app.setActivationPolicy(NSApplicationActivationPolicy::Regular);
        let frame = NSRect::new(NSPoint::new(120.0, 120.0), NSSize::new(800.0, 600.0));
        // SAFETY: a titled window over a standard content rect.
        let window = unsafe {
            NSWindow::initWithContentRect_styleMask_backing_defer(
                NSWindow::alloc(mtm),
                frame,
                NSWindowStyleMask::Titled,
                NSBackingStoreType::Buffered,
                false,
            )
        };
        // SAFETY: the page keeps the window alive.
        unsafe { window.setReleasedWhenClosed(false) };
        // SAFETY: a default configuration and a frame-sized web view on the main thread.
        let web = unsafe {
            WKWebView::initWithFrame_configuration(
                WKWebView::alloc(mtm),
                NSRect::new(NSPoint::new(0.0, 0.0), frame.size),
                &WKWebViewConfiguration::new(mtm),
            )
        };
        window.setContentView(Some(&web));
        window.makeKeyAndOrderFront(None);
        app.activate();
        Page { app, _window: window, web }
    }

    impl Page {
        fn load(&self, spinners: &[(u32, u32, u32)]) {
            let boxes: String = spinners
                .iter()
                .enumerate()
                .map(|(i, (x, y, size))| {
                    format!(r#"<span id="s{i}" class="spin" style="left:{x}px;top:{y}px;width:{size}px;height:{size}px"></span>"#)
                })
                .collect();
            let html = format!(
                r#"<!doctype html><style>
@keyframes turn {{ to {{ transform: rotate(360deg) }} }}
body {{ margin: 0; height: 2400px }}
.spin {{ position: absolute; box-sizing: border-box; border: 2px solid #ccc; border-top-color: #333;
  border-radius: 50%; animation: turn .75s linear infinite }}
</style><body>{boxes}</body>"#
            );
            // SAFETY: inline HTML with no base URL.
            unsafe { self.web.loadHTMLString_baseURL(&NSString::from_str(&html), None) };
            let deadline = Instant::now() + Duration::from_secs(10);
            while self.eval("document.readyState") != "complete" && Instant::now() < deadline {
                self.spin(Duration::from_millis(50));
            }
            self.eval("window.scrollTo(0, 20); 0");
            let all_composited = |page: &Page| {
                page.spinner_rects().into_iter().all(|rect| {
                    !matches!(rotation_at(&page.web, rect, None), SpinnerRotation::Missing)
                })
            };
            let deadline = Instant::now() + Duration::from_secs(10);
            while !all_composited(self) && Instant::now() < deadline {
                self.spin(Duration::from_millis(50));
            }
        }

        fn spinner_rects(&self) -> Vec<PageRect> {
            let json = self.eval(
                "JSON.stringify([...document.querySelectorAll('.spin')].map(e => { const r = e.getBoundingClientRect(); return [r.x, r.y, r.width, r.height]; }))",
            );
            let rects: Vec<[f64; 4]> = serde_json::from_str(&json).expect("spinner rects");
            rects.into_iter().map(|[x, y, width, height]| PageRect { x, y, width, height }).collect()
        }

        fn spin(&self, duration: Duration) {
            let deadline = Instant::now() + duration;
            while Instant::now() < deadline {
                let until = NSDate::dateWithTimeIntervalSinceNow(0.004);
                // SAFETY: the default mode on the main thread.
                let event = unsafe {
                    self.app.nextEventMatchingMask_untilDate_inMode_dequeue(
                        NSEventMask::Any,
                        Some(&until),
                        NSDefaultRunLoopMode,
                        true,
                    )
                };
                if let Some(event) = event {
                    self.app.sendEvent(&event);
                }
            }
        }

        fn eval(&self, script: &str) -> String {
            let result: Rc<RefCell<Option<String>>> = Rc::new(RefCell::new(None));
            let slot = Rc::clone(&result);
            let done = RcBlock::new(move |value: *mut AnyObject, _error: *mut NSError| {
                // SAFETY: WebKit passes a live result object or null.
                let text = unsafe { value.as_ref() }.map(|object| {
                    // SAFETY: every object answers `description` with a string.
                    let description: Retained<NSString> = unsafe { msg_send![object, description] };
                    description.to_string()
                });
                *slot.borrow_mut() = Some(text.unwrap_or_default());
            });
            // SAFETY: the completion block outlives the call.
            unsafe { self.web.evaluateJavaScript_completionHandler(&NSString::from_str(script), Some(&done)) };
            let deadline = Instant::now() + Duration::from_secs(5);
            while result.borrow().is_none() && Instant::now() < deadline {
                self.spin(Duration::from_millis(5));
            }
            let text = result.borrow_mut().take().expect("script result");
            text
        }
    }
}

fn main() {
    #[cfg(target_os = "macos")]
    native::run();
}
