use super::service::ClipboardError;

trait WindowsClipboardOps {
    fn open(&mut self) -> Result<(), ClipboardError>;
    fn close(&mut self);
    fn empty(&mut self) -> Result<(), ClipboardError>;
    fn write_secret_formats(&mut self, text: &str) -> Result<(), ClipboardError>;
    fn sequence_number(&self) -> u32;
}

struct OpenGuard<'a, O: WindowsClipboardOps> {
    ops: &'a mut O,
}

impl<'a, O: WindowsClipboardOps> OpenGuard<'a, O> {
    fn acquire(ops: &'a mut O) -> Result<Self, ClipboardError> {
        ops.open()?;
        Ok(Self { ops })
    }
}

impl<O: WindowsClipboardOps> Drop for OpenGuard<'_, O> {
    fn drop(&mut self) {
        self.ops.close();
    }
}

fn write_with_ops(ops: &mut impl WindowsClipboardOps, text: &str) -> Result<u64, ClipboardError> {
    let guard = OpenGuard::acquire(ops)?;
    guard.ops.empty()?;
    if let Err(err) = guard.ops.write_secret_formats(text) {
        let _ = guard.ops.empty();
        return Err(err);
    }
    // Read the change counter while still holding the clipboard open so no
    // other application can write between our write and reading the counter.
    let seq = guard.ops.sequence_number();
    if seq == 0 {
        let _ = guard.ops.empty();
        return Err(ClipboardError::Backend(
            "Clipboard change counter is unavailable".into(),
        ));
    }
    Ok(seq as u64)
}

fn clear_with_ops(ops: &mut impl WindowsClipboardOps, copy: u64) -> Result<(), ClipboardError> {
    if copy == 0 {
        return Ok(());
    }
    let guard = OpenGuard::acquire(ops)?;
    // Check ownership and empty while holding the clipboard open so no other
    // application can write between the check and the clear.
    if guard.ops.sequence_number() as u64 != copy {
        return Ok(());
    }
    guard.ops.empty()
}

#[cfg(target_os = "windows")]
mod win32 {
    use std::ptr;
    use std::thread;
    use std::time::Duration;

    use windows_sys::Win32::Foundation::HANDLE;
    use windows_sys::Win32::System::DataExchange::{
        CloseClipboard, EmptyClipboard, GetClipboardSequenceNumber, OpenClipboard,
        RegisterClipboardFormatW, SetClipboardData,
    };
    use windows_sys::Win32::System::Memory::{
        GlobalAlloc, GlobalFree, GlobalLock, GlobalUnlock, GMEM_MOVEABLE,
    };
    use windows_sys::Win32::System::Ole::CF_UNICODETEXT;

    use super::{ClipboardError, WindowsClipboardOps};

    pub(super) struct Win32Clipboard;

    fn set_global_bytes(format: u32, bytes: &[u8]) -> Result<(), ClipboardError> {
        // SAFETY: GlobalAlloc returns a moveable HGLOBAL owned by us until
        // SetClipboardData succeeds, after which the system owns it.
        unsafe {
            let handle = GlobalAlloc(GMEM_MOVEABLE, bytes.len());
            if handle.is_null() {
                return Err(ClipboardError::Backend("GlobalAlloc failed".into()));
            }
            let ptr = GlobalLock(handle) as *mut u8;
            if ptr.is_null() {
                GlobalFree(handle);
                return Err(ClipboardError::Backend("GlobalLock failed".into()));
            }
            ptr::copy_nonoverlapping(bytes.as_ptr(), ptr, bytes.len());
            GlobalUnlock(handle);
            if SetClipboardData(format, handle as HANDLE).is_null() {
                GlobalFree(handle);
                return Err(ClipboardError::Backend("SetClipboardData failed".into()));
            }
        }
        Ok(())
    }

    fn set_exclusion_marker(name: &str) -> Result<(), ClipboardError> {
        let wide: Vec<u16> = name.encode_utf16().chain(std::iter::once(0)).collect();
        // SAFETY: wide is NUL-terminated UTF-16.
        let format = unsafe { RegisterClipboardFormatW(wide.as_ptr()) };
        if format == 0 {
            return Err(ClipboardError::Backend(format!(
                "RegisterClipboardFormatW({name}) failed"
            )));
        }
        let zero: [u8; 4] = 0u32.to_ne_bytes();
        set_global_bytes(format, &zero)
    }

    impl WindowsClipboardOps for Win32Clipboard {
        fn open(&mut self) -> Result<(), ClipboardError> {
            for attempt in 0..5 {
                // SAFETY: NULL owner associates the open clipboard with the current task.
                if unsafe { OpenClipboard(ptr::null_mut()) } != 0 {
                    return Ok(());
                }
                if attempt < 4 {
                    thread::sleep(Duration::from_millis(10));
                }
            }
            Err(ClipboardError::Backend("OpenClipboard failed".into()))
        }

        fn close(&mut self) {
            // SAFETY: only called by OpenGuard after OpenClipboard succeeded.
            unsafe {
                CloseClipboard();
            }
        }

        fn empty(&mut self) -> Result<(), ClipboardError> {
            // SAFETY: called while holding the clipboard open.
            if unsafe { EmptyClipboard() } == 0 {
                return Err(ClipboardError::Backend("EmptyClipboard failed".into()));
            }
            Ok(())
        }

        fn write_secret_formats(&mut self, text: &str) -> Result<(), ClipboardError> {
            let utf16: Vec<u16> = text.encode_utf16().chain(std::iter::once(0)).collect();
            let bytes =
                // SAFETY: utf16 is a contiguous slice of u16; reinterpreting as bytes matches CF_UNICODETEXT.
                unsafe { std::slice::from_raw_parts(utf16.as_ptr() as *const u8, utf16.len() * 2) };
            set_global_bytes(CF_UNICODETEXT as u32, bytes)?;
            set_exclusion_marker("ExcludeClipboardContentFromMonitorProcessing")?;
            set_exclusion_marker("CanIncludeInClipboardHistory")?;
            set_exclusion_marker("CanUploadToCloudClipboard")?;
            Ok(())
        }

        fn sequence_number(&self) -> u32 {
            // SAFETY: takes no arguments and reads the clipboard change counter.
            unsafe { GetClipboardSequenceNumber() }
        }
    }
}

#[cfg(target_os = "windows")]
pub(super) fn write(text: String) -> Result<u64, ClipboardError> {
    let mut ops = win32::Win32Clipboard;
    write_with_ops(&mut ops, &text)
}

#[cfg(target_os = "windows")]
pub(super) fn clear(copy: u64) -> Result<(), ClipboardError> {
    let mut ops = win32::Win32Clipboard;
    clear_with_ops(&mut ops, copy)
}

#[cfg(test)]
mod tests {
    use super::*;

    struct FakeWinClipboard {
        is_open: bool,
        seq: u32,
        counter_unavailable: bool,
        fail_after_text: bool,
        content: Option<String>,
        events: Vec<&'static str>,
    }

    impl FakeWinClipboard {
        fn new(seq: u32) -> Self {
            Self {
                is_open: false,
                seq,
                counter_unavailable: false,
                fail_after_text: false,
                content: None,
                events: Vec::new(),
            }
        }
    }

    impl WindowsClipboardOps for FakeWinClipboard {
        fn open(&mut self) -> Result<(), ClipboardError> {
            assert!(!self.is_open, "double open");
            self.is_open = true;
            self.events.push("open");
            Ok(())
        }

        fn close(&mut self) {
            assert!(self.is_open, "close without open");
            self.is_open = false;
            self.events.push("close");
        }

        fn empty(&mut self) -> Result<(), ClipboardError> {
            assert!(self.is_open, "empty must hold clipboard open");
            self.content = None;
            if !self.counter_unavailable {
                self.seq = self.seq.wrapping_add(1).max(1);
            }
            self.events.push("empty");
            Ok(())
        }

        fn write_secret_formats(&mut self, text: &str) -> Result<(), ClipboardError> {
            assert!(self.is_open, "write must hold clipboard open");
            self.content = Some(text.to_string());
            if !self.counter_unavailable {
                self.seq = self.seq.wrapping_add(1).max(1);
            }
            self.events.push("write");
            if self.fail_after_text {
                return Err(ClipboardError::Backend("privacy marker failed".into()));
            }
            Ok(())
        }

        fn sequence_number(&self) -> u32 {
            assert!(self.is_open, "sequence check must hold clipboard open");
            if self.counter_unavailable {
                0
            } else {
                self.seq
            }
        }
    }

    #[test]
    fn write_reads_sequence_counter_while_holding_clipboard_open() {
        let mut fake = FakeWinClipboard::new(10);
        let copy = write_with_ops(&mut fake, "secret-value").expect("write succeeds");
        assert_eq!(copy, 12);
        assert_eq!(fake.content.as_deref(), Some("secret-value"));
        assert!(!fake.is_open);
        assert_eq!(fake.events, vec!["open", "empty", "write", "close"]);
    }

    #[test]
    fn write_fails_and_clears_when_sequence_counter_is_unavailable() {
        let mut fake = FakeWinClipboard::new(0);
        fake.counter_unavailable = true;
        let err = write_with_ops(&mut fake, "secret-value").expect_err("zero counter must fail");
        assert!(err.to_string().contains("unavailable"));
        assert_eq!(fake.content, None);
        assert!(!fake.is_open);
        assert_eq!(fake.events, vec!["open", "empty", "write", "empty", "close"]);
    }

    #[test]
    fn write_empties_clipboard_when_privacy_marker_fails_after_text_is_set() {
        let mut fake = FakeWinClipboard::new(10);
        fake.fail_after_text = true;
        let err = write_with_ops(&mut fake, "secret-value")
            .expect_err("privacy marker failure must error");
        assert!(err.to_string().contains("privacy marker failed"));
        assert_eq!(fake.content, None);
        assert!(!fake.is_open);
        assert_eq!(fake.events, vec!["open", "empty", "write", "empty", "close"]);
    }

    #[test]
    fn clear_checks_sequence_and_empties_while_holding_clipboard_open() {
        let mut fake = FakeWinClipboard::new(10);
        let copy = write_with_ops(&mut fake, "secret-value").expect("write succeeds");
        fake.events.clear();

        clear_with_ops(&mut fake, copy).expect("clear succeeds");
        assert_eq!(fake.content, None);
        assert!(!fake.is_open);
        assert_eq!(fake.events, vec!["open", "empty", "close"]);
    }

    #[test]
    fn clear_does_not_empty_when_another_app_changed_the_sequence_counter() {
        let mut fake = FakeWinClipboard::new(10);
        let copy = write_with_ops(&mut fake, "secret-value").expect("write succeeds");
        fake.content = Some("user-copy".into());
        fake.seq += 1;
        fake.events.clear();

        clear_with_ops(&mut fake, copy).expect("clear is a no-op");
        assert_eq!(fake.content.as_deref(), Some("user-copy"));
        assert!(!fake.is_open);
        assert_eq!(fake.events, vec!["open", "close"]);
    }
}
