use std::ffi::CStr;

use objc2::rc::Retained;
use objc2_core_foundation::CGPoint;
use objc2_quartz_core::CALayer;
use objc2_web_kit::WKWebView;

use crate::judge::{judge, AnimatedLayer, Layers};
use crate::{PageRect, SpinnerRotation};

/// The composited rotation at `rect` in `web`'s page, against the `previous`
/// angle the caller saw there. Runs on the main thread, which owns the web view.
pub fn rotation_at(web: &WKWebView, rect: PageRect, previous: Option<f64>) -> SpinnerRotation {
    judge(&read(web), &rect, previous)
}

/// The kernel's own record of running under a hypervisor, where WebKit builds
/// no scrolling tree and may composite outside this process.
pub fn virtual_machine() -> Result<bool, std::io::Error> {
    const NAME: &CStr = c"kern.hv_vmm_present";
    let mut value: libc::c_int = 0;
    let mut size = std::mem::size_of::<libc::c_int>();
    // SAFETY: an integer sysctl read into a buffer of its size.
    let status = unsafe {
        libc::sysctlbyname(
            NAME.as_ptr(),
            (&mut value as *mut libc::c_int).cast(),
            &mut size,
            std::ptr::null_mut(),
            0,
        )
    };
    if status != 0 {
        return Err(std::io::Error::last_os_error());
    }
    Ok(value == 1)
}

fn read(web: &WKWebView) -> Layers {
    let Some(root) = web.layer() else {
        return Layers::InProcess(Vec::new());
    };
    let mut walk = Walk { root: &root, layers: Vec::new(), hosted: false };
    walk.visit(&root);
    if walk.hosted && walk.layers.is_empty() {
        return Layers::OutOfProcess;
    }
    Layers::InProcess(walk.layers)
}

struct Walk<'a> {
    root: &'a CALayer,
    layers: Vec<AnimatedLayer>,
    hosted: bool,
}

impl Walk<'_> {
    fn visit(&mut self, layer: &CALayer) {
        if layer.class().name().to_bytes() == b"CALayerHost" {
            self.hosted = true;
        }
        if layer.animationKeys().is_some_and(|keys| keys.count() > 0) {
            self.layers.push(AnimatedLayer {
                frame: self.page_frame(layer),
                rotation_degrees: presented_rotation(layer),
            });
        }
        // SAFETY: the sublayer array holds CALayer instances.
        let sublayers: Option<Retained<_>> = unsafe { layer.sublayers() };
        for sublayer in sublayers.iter().flat_map(|array| array.iter()) {
            self.visit(&sublayer);
        }
    }

    /// The layer's own bounds in the root's space, from the top left. Converting
    /// the center through the model layer keeps a rotation about it out of the box.
    fn page_frame(&self, layer: &CALayer) -> PageRect {
        let bounds = layer.bounds();
        let center = layer.convertPoint_toLayer(
            CGPoint::new(
                bounds.origin.x + bounds.size.width / 2.0,
                bounds.origin.y + bounds.size.height / 2.0,
            ),
            Some(self.root),
        );
        let root = self.root.bounds();
        let x = center.x - root.origin.x;
        let y = if self.root.isGeometryFlipped() {
            center.y - root.origin.y
        } else {
            root.origin.y + root.size.height - center.y
        };
        PageRect {
            x: x - bounds.size.width / 2.0,
            y: y - bounds.size.height / 2.0,
            width: bounds.size.width,
            height: bounds.size.height,
        }
    }
}

fn presented_rotation(layer: &CALayer) -> Option<f64> {
    // SAFETY: the presentation copy is a CALayer read on the main thread.
    let presented = unsafe { layer.presentationLayer() }?;
    let transform = presented.transform();
    Some(transform.m12.atan2(transform.m11).to_degrees())
}
