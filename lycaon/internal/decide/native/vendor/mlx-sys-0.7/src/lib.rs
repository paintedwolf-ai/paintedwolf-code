#![allow(non_upper_case_globals)]
#![allow(non_camel_case_types)]
#![allow(non_snake_case)]
#![allow(clippy::all)]

include!(concat!(env!("OUT_DIR"), "/bindings.rs"));

/// Waits until the calling thread's default stream has finished its submitted
/// work and MLX has released the buffers that work held. The error is the
/// status MLX returned; its message goes to the installed error handler.
pub fn synchronize_default_stream() -> Result<(), std::os::raw::c_int> {
    // SAFETY: the call takes no arguments and MLX reports its exceptions as a status.
    match unsafe { mlx_synchronize_default() } {
        0 => Ok(()),
        status => Err(status),
    }
}
