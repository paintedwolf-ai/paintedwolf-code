#[cfg(target_os = "macos")]
mod native {
    use std::cell::RefCell;
    use std::rc::Rc;
    use std::time::{Duration, Instant};

    use block2::RcBlock;
    use composite_layers::{AnimatedLayer, Composite, PageRect};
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
    const TOLERANCE: f64 = 1.0;

    struct Page {
        app: Retained<NSApplication>,
        _window: Retained<NSWindow>,
        web: Retained<WKWebView>,
    }

    pub(super) fn run() {
        let mtm = MainThreadMarker::new().expect("web view tests run on the main thread");
        autoreleasepool(|_| {
            let page = open(mtm);
            let spinners = generated_spinners();
            page.load(&spinners);
            let virtual_machine = hypervisor_guest();
            if virtual_machine && composite_layers::read(&page.web) == Composite::OutOfProcess {
                println!("webkit layer checks: this virtual machine composites out of process");
                return;
            }
            each_spinner_rotates_at_its_page_rect(&page, spinners.len());
            a_natively_removed_animation_leaves_no_rotation_at_its_rect(&page);
        });
        println!("webkit layer checks: 2 passed");
    }

    /// Spinner boxes spread over the page, then scrolled, so page coordinates are
    /// checked away from the origin and through a document scroll.
    fn generated_spinners() -> Vec<(u32, u32, u32)> {
        (0..6u32).map(|i| (17 + i * 97 % 640, 23 + i * 131 % 900, 10 + 2 * (i % 4))).collect()
    }

    fn each_spinner_rotates_at_its_page_rect(page: &Page, count: usize) {
        let mut previous: Vec<Option<f64>> = vec![None; count];
        for sample in 0..SAMPLES {
            let rects = page.spinner_rects();
            let composite = composite_layers::read(&page.web);
            for (index, rect) in rects.iter().enumerate() {
                let layer = layer_at(&composite, rect)
                    .unwrap_or_else(|| panic!("sample {sample}: no animated layer at spinner {index} {rect:?} in {composite:?}"));
                assert!(!layer.animation_keys.is_empty());
                let angle = layer.rotation_degrees.expect("presented rotation");
                if let Some(before) = previous[index] {
                    assert!(
                        angle_moved(before, angle),
                        "sample {sample}: spinner {index} stayed at {angle} degrees"
                    );
                }
                previous[index] = Some(angle);
            }
            page.spin(SAMPLE);
        }
    }

    fn a_natively_removed_animation_leaves_no_rotation_at_its_rect(page: &Page) {
        let rects = page.spinner_rects();
        let removed = remove_all_animations(&page.web.layer().expect("web view layer"));
        assert!(removed >= rects.len(), "removed animations from {removed} layers");

        let composite = composite_layers::read(&page.web);
        for rect in &rects {
            assert!(layer_at(&composite, rect).is_none(), "rotation at {rect:?} survived removal: {composite:?}");
        }
        assert_eq!(page.eval("String(document.getElementById('s0').getAnimations()[0].playState)"), "running");
    }

    fn layer_at<'a>(composite: &'a Composite, rect: &PageRect) -> Option<&'a AnimatedLayer> {
        let Composite::Layers { layers } = composite else { return None };
        layers.iter().find(|layer| layer.frame.matches(rect, TOLERANCE))
    }

    fn angle_moved(before: f64, after: f64) -> bool {
        let delta = (after - before).rem_euclid(360.0);
        delta.min(360.0 - delta) > 1.0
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
                let rects = page.spinner_rects();
                let composite = composite_layers::read(&page.web);
                composite == Composite::OutOfProcess || rects.iter().all(|rect| layer_at(&composite, rect).is_some())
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

    fn hypervisor_guest() -> bool {
        let mut value: libc::c_int = 0;
        let mut size = std::mem::size_of::<libc::c_int>();
        // SAFETY: a sysctl that writes one int into `value`.
        let status = unsafe {
            libc::sysctlbyname(
                c"kern.hv_vmm_present".as_ptr(),
                (&mut value as *mut libc::c_int).cast(),
                &mut size,
                std::ptr::null_mut(),
                0,
            )
        };
        status == 0 && value == 1
    }
}

fn main() {
    #[cfg(target_os = "macos")]
    native::run();
}
