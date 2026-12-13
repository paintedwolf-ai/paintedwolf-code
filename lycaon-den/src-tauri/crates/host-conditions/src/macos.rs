use std::ffi::CStr;

use objc2::rc::Retained;
use objc2::runtime::AnyObject;
use objc2::{msg_send, MainThreadMarker};
use objc2_app_kit::{NSApplication, NSWindow, NSWindowOcclusionState};
use objc2_core_graphics::CGSessionCopyCurrentDictionary;
use objc2_foundation::{ns_string, NSDictionary, NSProcessInfo, NSString};

use crate::{memory_pressure, thermal_state, HostConditions, MemoryPressure};

/// Reads `window`'s conditions and the machine's, on the main thread that owns the window.
pub fn read(window: &NSWindow) -> HostConditions {
    let app = NSApplication::sharedApplication(MainThreadMarker::from(window));
    let process = NSProcessInfo::processInfo();
    HostConditions::Macos {
        window_visible: window.occlusionState().contains(NSWindowOcclusionState::Visible),
        miniaturized: window.isMiniaturized(),
        key_window: window.isKeyWindow(),
        app_active: app.isActive(),
        screen_locked: screen_locked(),
        thermal_state: thermal_state(process.thermalState().0),
        low_power_mode: process.isLowPowerModeEnabled(),
        memory_pressure: pressure_level().map_or(MemoryPressure::Unknown, memory_pressure),
    }
}

fn screen_locked() -> Option<bool> {
    let session = CGSessionCopyCurrentDictionary()?;
    // SAFETY: CFDictionary is toll-free bridged to NSDictionary, and the session
    // dictionary's keys are strings.
    let session: &NSDictionary<NSString, AnyObject> =
        unsafe { &*(&*session as *const _ as *const NSDictionary<NSString, AnyObject>) };
    let locked: Option<Retained<AnyObject>> = session.objectForKey(ns_string!("CGSSessionScreenIsLocked"));
    // SAFETY: the value is an NSNumber, which answers boolValue.
    Some(locked.is_some_and(|value| unsafe { msg_send![&*value, boolValue] }))
}

fn pressure_level() -> Option<i32> {
    const NAME: &CStr = c"kern.memorystatus_vm_pressure_level";
    let mut value: libc::c_int = 0;
    let mut size = std::mem::size_of::<libc::c_int>();
    // SAFETY: an integer sysctl read into a buffer of its size.
    let status = unsafe {
        libc::sysctlbyname(NAME.as_ptr(), (&mut value as *mut libc::c_int).cast(), &mut size, std::ptr::null_mut(), 0)
    };
    (status == 0).then_some(value)
}
