//! Capture first-decision logits from identical cold and restored prompt tokens.
use mlx_rs::{Dtype, memory};
use nativegen::{
    execution::Backend,
    mlx_engine::{Cache, Logits, Model, Result, backend::Mlx},
};
use serde::Deserialize;
use std::path::Path;

#[derive(Deserialize)]
struct Fixture {
    prompt_tokens: Vec<i32>,
    checkpoint_tokens: usize,
}

fn prefill(model: &Model, cache: &mut Cache, tokens: &[i32], final_row: bool) -> Result<Vec<f32>> {
    let mut chunks = tokens.chunks(128).peekable();
    while let Some(chunk) = chunks.next() {
        if final_row && chunks.peek().is_none() {
            let row = model
                .forward(chunk, cache, Logits::Last)?
                .ok_or("missing logits")?;
            let row = row.as_dtype(Dtype::Float32)?;
            cache.evaluate_with(&[&row])?;
            let row = row.as_slice::<f32>();
            if row.len() != 262144 || !row.iter().all(|x| x.is_finite()) {
                return Err("invalid first-decision logits".into());
            }
            return Ok(row.to_vec());
        }
        model.forward(chunk, cache, Logits::None)?;
        cache.evaluate()?;
    }
    Ok(Vec::new())
}

pub fn run(directory: &Path, file: &Path, out: &Path) -> Result<()> {
    let fixture: Fixture = serde_json::from_slice(&std::fs::read(file)?)?;
    if fixture.checkpoint_tokens == 0
        || fixture.checkpoint_tokens >= fixture.prompt_tokens.len()
        || fixture.prompt_tokens.len() >= 65536
    {
        return Err("invalid probe boundary".into());
    }
    let context = fixture.prompt_tokens.len() + 1;
    let budget = Mlx::plan(directory, context, 128)?.device_reservation_bytes;
    memory::set_memory_limit(budget as usize)?;
    memory::set_wired_limit(0)?;
    memory::set_cache_limit(128 << 20)?;
    let model = Model::load(directory)?;
    let mut cache = Cache::new(context, model.profile)?;
    let (prefix, suffix) = fixture.prompt_tokens.split_at(fixture.checkpoint_tokens);
    prefill(&model, &mut cache, prefix, false)?;
    let retained = cache.clone();
    for (mode, mut state) in [("cold", cache), ("cached", retained)] {
        let row = prefill(&model, &mut state, suffix, true)?;
        let bytes: Vec<u8> = row.iter().flat_map(|f| f.to_le_bytes()).collect();
        std::fs::write(out.with_extension(format!("{mode}.f32")), bytes)?;
    }
    Ok(())
}
