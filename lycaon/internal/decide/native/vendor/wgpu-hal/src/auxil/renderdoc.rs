//! RenderDoc integration - <https://renderdoc.org/>
#![cfg_attr(not(any(feature = "gles", feature = "vulkan")), allow(dead_code))]

use alloc::format;
use alloc::string::String;
use core::{ffi, ptr};

/// The dynamically loaded RenderDoc API function table
#[repr(C)]
#[derive(Debug)]
pub struct RenderDocApi {
    api: renderdoc_sys::RENDERDOC_API_1_4_1,
    lib: libloading::Library,
}

unsafe impl Send for RenderDocApi {}
unsafe impl Sync for RenderDocApi {}

/// RenderDoc API type
#[derive(Debug)]
pub enum RenderDoc {
    /// RenderDoc functionality is available
    Available {
        /// RenderDoc API with function pointers
        api: RenderDocApi,
    },
    /// RenderDoc functionality is _not_ available
    NotAvailable {
        /// A description why renderdoc functionality is not available
        reason: String,
    },
}

// TODO: replace with libloading API once supported
#[cfg(unix)]
const RTLD_NOLOAD: i32 = 0x4;

type GetApiFn = unsafe extern "C" fn(version: u32, out: *mut *mut ffi::c_void) -> i32;

unsafe fn resolve_renderdoc_api(
    renderdoc_filename: &str,
    get_api: GetApiFn,
    renderdoc_lib: libloading::Library,
) -> RenderDoc {
    let mut obj = ptr::null_mut();
    match unsafe { get_api(10401, &mut obj) } {
        1 => {
            let api_ptr = obj.cast::<renderdoc_sys::RENDERDOC_API_1_4_1>();
            if api_ptr.is_null() || !api_ptr.is_aligned() {
                return RenderDoc::NotAvailable {
                    reason: format!(
                        "RenderDoc library '{renderdoc_filename}' returned an invalid API pointer"
                    ),
                };
            }
            RenderDoc::Available {
                api: RenderDocApi {
                    api: unsafe { *api_ptr },
                    lib: renderdoc_lib,
                },
            }
        }
        return_value => RenderDoc::NotAvailable {
            reason: format!(
                "Unable to get API from renderdoc library '{renderdoc_filename}': {return_value}"
            ),
        },
    }
}

impl RenderDoc {
    pub unsafe fn new() -> Self {
        #[cfg(windows)]
        let renderdoc_filename = "renderdoc.dll";
        #[cfg(all(unix, not(target_os = "android")))]
        let renderdoc_filename = "librenderdoc.so";
        #[cfg(target_os = "android")]
        let renderdoc_filename = "libVkLayer_GLES_RenderDoc.so";

        #[cfg(unix)]
        let renderdoc_result: Result<libloading::Library, libloading::Error> = unsafe {
            libloading::os::unix::Library::open(
                Some(renderdoc_filename),
                libloading::os::unix::RTLD_NOW | RTLD_NOLOAD,
            )
        }
        .map(|lib| lib.into());

        #[cfg(windows)]
        let renderdoc_result: Result<libloading::Library, libloading::Error> =
            libloading::os::windows::Library::open_already_loaded(renderdoc_filename)
                .map(|lib| lib.into());

        let renderdoc_lib = match renderdoc_result {
            Ok(lib) => lib,
            Err(e) => {
                return RenderDoc::NotAvailable {
                    reason: format!(
                        "Unable to load renderdoc library '{renderdoc_filename}': {e:?}"
                    ),
                }
            }
        };

        let get_api: GetApiFn =
            match unsafe { renderdoc_lib.get::<GetApiFn>(c"RENDERDOC_GetAPI".to_bytes()) } {
                Ok(api) => *api,
                Err(e) => {
                    return RenderDoc::NotAvailable {
                        reason: format!(
                            "Unable to get RENDERDOC_GetAPI from renderdoc library '{renderdoc_filename}': {e:?}"
                        ),
                    }
                }
            };
        unsafe { resolve_renderdoc_api(renderdoc_filename, get_api, renderdoc_lib) }
    }
}

impl Default for RenderDoc {
    fn default() -> Self {
        if !cfg!(debug_assertions) {
            return RenderDoc::NotAvailable {
                reason: "RenderDoc support is only enabled with 'debug_assertions'".into(),
            };
        }
        unsafe { Self::new() }
    }
}
/// An implementation specific handle
pub type Handle = *mut ffi::c_void;

impl RenderDoc {
    /// Start a RenderDoc frame capture
    pub unsafe fn start_frame_capture(&self, device_handle: Handle, window_handle: Handle) -> bool {
        match *self {
            Self::Available { api: ref entry } => {
                unsafe { entry.api.StartFrameCapture.unwrap()(device_handle, window_handle) };
                true
            }
            Self::NotAvailable { ref reason } => {
                log::warn!("Could not start RenderDoc frame capture: {reason}");
                false
            }
        }
    }

    /// End a RenderDoc frame capture
    pub unsafe fn end_frame_capture(&self, device_handle: Handle, window_handle: Handle) {
        match *self {
            Self::Available { api: ref entry } => {
                unsafe { entry.api.EndFrameCapture.unwrap()(device_handle, window_handle) };
            }
            Self::NotAvailable { ref reason } => {
                log::warn!("Could not end RenderDoc frame capture: {reason}")
            }
        };
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use core::mem;
    use core::sync::atomic::{AtomicUsize, Ordering};

    static START_CALLS: AtomicUsize = AtomicUsize::new(0);
    static END_CALLS: AtomicUsize = AtomicUsize::new(0);

    unsafe extern "C" fn stub_start_capture(_device: Handle, _window: Handle) {
        START_CALLS.fetch_add(1, Ordering::SeqCst);
    }

    unsafe extern "C" fn stub_end_capture(_device: Handle, _window: Handle) -> u32 {
        END_CALLS.fetch_add(1, Ordering::SeqCst);
        1
    }

    fn current_process_library() -> libloading::Library {
        #[cfg(unix)]
        {
            libloading::os::unix::Library::this().into()
        }
        #[cfg(windows)]
        {
            libloading::os::windows::Library::this()
                .expect("open current executable module")
                .into()
        }
    }

    unsafe extern "C" fn get_api_null_on_success(
        _version: u32,
        out: *mut *mut ffi::c_void,
    ) -> i32 {
        unsafe { *out = ptr::null_mut() };
        1
    }

    unsafe extern "C" fn get_api_misaligned_on_success(
        _version: u32,
        out: *mut *mut ffi::c_void,
    ) -> i32 {
        unsafe { *out = ptr::without_provenance_mut(1) };
        1
    }

    unsafe extern "C" fn get_api_failure(_version: u32, out: *mut *mut ffi::c_void) -> i32 {
        unsafe { *out = ptr::null_mut() };
        0
    }

    unsafe extern "C" fn get_api_valid(version: u32, out: *mut *mut ffi::c_void) -> i32 {
        assert_eq!(version, 10401);
        static mut TABLE: renderdoc_sys::RENDERDOC_API_1_4_1 = unsafe { mem::zeroed() };
        unsafe {
            TABLE.StartFrameCapture = Some(stub_start_capture);
            TABLE.EndFrameCapture = Some(stub_end_capture);
            *out = ptr::addr_of_mut!(TABLE).cast::<ffi::c_void>();
        }
        1
    }

    #[test]
    fn absent_library_maps_to_not_available() {
        let rd = unsafe { RenderDoc::new() };
        assert!(matches!(rd, RenderDoc::NotAvailable { .. }));
        let default_rd = RenderDoc::default();
        assert!(matches!(default_rd, RenderDoc::NotAvailable { .. }));
    }

    #[test]
    fn invalid_output_maps_to_not_available() {
        let null_rd = unsafe {
            resolve_renderdoc_api("test-renderdoc", get_api_null_on_success, current_process_library())
        };
        assert!(matches!(null_rd, RenderDoc::NotAvailable { .. }));

        let misaligned_rd = unsafe {
            resolve_renderdoc_api(
                "test-renderdoc",
                get_api_misaligned_on_success,
                current_process_library(),
            )
        };
        assert!(matches!(misaligned_rd, RenderDoc::NotAvailable { .. }));

        let failed_rd = unsafe {
            resolve_renderdoc_api("test-renderdoc", get_api_failure, current_process_library())
        };
        assert!(matches!(failed_rd, RenderDoc::NotAvailable { .. }));
    }

    #[test]
    fn valid_api_pointer_retains_library_and_dispatches_capture() {
        START_CALLS.store(0, Ordering::SeqCst);
        END_CALLS.store(0, Ordering::SeqCst);

        let rd = unsafe {
            resolve_renderdoc_api("test-renderdoc", get_api_valid, current_process_library())
        };
        match &rd {
            RenderDoc::Available { api } => {
                // Library handle stays owned by RenderDocApi for its entire lifetime.
                let _retained_lib: &libloading::Library = &api.lib;
            }
            RenderDoc::NotAvailable { reason } => panic!("expected Available, got: {reason}"),
        }

        assert!(unsafe { rd.start_frame_capture(ptr::null_mut(), ptr::null_mut()) });
        unsafe { rd.end_frame_capture(ptr::null_mut(), ptr::null_mut()) };
        assert_eq!(START_CALLS.load(Ordering::SeqCst), 1);
        assert_eq!(END_CALLS.load(Ordering::SeqCst), 1);
    }
}
