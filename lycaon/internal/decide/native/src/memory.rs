use crate::{
    device::Selected,
    error::{Error, Result},
};

#[derive(Clone, Copy, Debug, Default)]
pub struct Limits {
    pub resident: usize,
    pub peak: usize,
}

impl Limits {
    pub(crate) fn configure(self, selected: &Selected) -> Result<()> {
        if self.resident == 0 && self.peak == 0 {
            return Ok(());
        }
        if self.resident == 0 || self.peak <= self.resident {
            return Err(Error::Device("invalid memory limits".into()));
        }
        #[cfg(feature = "mlx")]
        if matches!(selected, Selected::Mlx) {
            mlx_rs::memory::set_memory_limit(self.peak)?;
            return self.begin();
        }
        let _ = selected;
        Err(Error::Device("this adapter cannot share transient workspace".into()))
    }

    pub(crate) fn begin(self) -> Result<()> {
        #[cfg(feature = "mlx")]
        if self.peak != 0 {
            mlx_rs::memory::reset_peak_memory()?;
        }
        Ok(())
    }

    pub(crate) fn finish(self) -> Result<()> {
        #[cfg(feature = "mlx")]
        {
            if self.peak != 0 {
                release_finished_work()?;
            }
            self.finish_with(
                mlx_rs::memory::peak_memory,
                mlx_rs::memory::active_memory,
                mlx_rs::memory::cache_memory,
                mlx_rs::memory::clear_cache,
            )
        }
        #[cfg(not(feature = "mlx"))]
        {
            Ok(())
        }
    }

    #[cfg(any(feature = "mlx", test))]
    fn finish_with<E: Into<Error>>(
        self,
        peak_memory: impl Fn() -> std::result::Result<usize, E>,
        active_memory: impl Fn() -> std::result::Result<usize, E>,
        cache_memory: impl Fn() -> std::result::Result<usize, E>,
        mut clear_cache: impl FnMut() -> std::result::Result<(), E>,
    ) -> Result<()> {
        if self.peak != 0 {
            if peak_memory().map_err(Into::into)? > self.peak {
                return Err(Error::Device("execution exceeded its memory reservation".into()));
            }
            if active_memory().map_err(Into::into)? + cache_memory().map_err(Into::into)?
                > self.resident
            {
                clear_cache().map_err(Into::into)?;
            }
            if active_memory().map_err(Into::into)? + cache_memory().map_err(Into::into)?
                > self.resident
            {
                return Err(Error::Device(
                    "idle allocation exceeded its resident reservation".into(),
                ));
            }
        }
        Ok(())
    }
}

/// Wait until MLX has released the buffers of finished work. A result can be read
/// before that, and memory measured then still counts them.
#[cfg(feature = "mlx")]
fn release_finished_work() -> Result<()> {
    mlx_sys::synchronize_default_stream()
        .map_err(|status| Error::Mlx(format!("wait for finished work: status {status}")))
}

#[cfg(test)]
mod tests {
    use std::cell::Cell;

    use super::*;

    #[test]
    fn sharing_requires_a_supported_adapter_and_complete_limits() {
        assert!(Limits::default().configure(&Selected::Cpu).is_ok());
        for (resident, peak) in [(0, 1), (1, 0), (1, 1), (2, 1), (1, 2)] {
            assert!(Limits { resident, peak }.configure(&Selected::Cpu).is_err());
        }
    }

    #[test]
    fn finish_rejects_peak_above_limit_even_when_active_and_cache_stay_within_resident() {
        let limits = Limits { resident: 100, peak: 200 };
        let err = limits
            .finish_with(|| Ok::<_, Error>(201), || Ok(30), || Ok(40), || Ok(()))
            .unwrap_err();
        assert!(
            matches!(err, Error::Device(ref msg) if msg.contains("execution exceeded its memory reservation")),
            "unexpected error: {err:?}"
        );

        assert!(
            limits
                .finish_with(|| Ok::<_, Error>(200), || Ok(30), || Ok(40), || Ok(()))
                .is_ok()
        );

        let cache = Cell::new(50usize);
        let cleared = Cell::new(0usize);
        assert!(
            limits
                .finish_with(
                    || Ok::<_, Error>(200),
                    || Ok(60),
                    || Ok(cache.get()),
                    || {
                        cleared.set(cleared.get() + 1);
                        cache.set(10);
                        Ok(())
                    },
                )
                .is_ok()
        );
        assert_eq!(cleared.get(), 1);

        let idle_err = limits
            .finish_with(|| Ok::<_, Error>(200), || Ok(101), || Ok(0), || Ok(()))
            .unwrap_err();
        assert!(
            matches!(idle_err, Error::Device(ref msg) if msg.contains("idle allocation exceeded its resident reservation")),
            "unexpected error: {idle_err:?}"
        );
    }
}
