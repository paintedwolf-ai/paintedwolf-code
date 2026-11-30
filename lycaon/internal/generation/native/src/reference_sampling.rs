//! Run the production sampler on logit rows from an independent forward pass.
use nativegen::{
    output_contract::Contract,
    protocol,
    rendering::Renderer,
    sampler::{Rng, Sampling},
};
use serde::Deserialize;
use std::{io, path::Path};

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Trial {
    seed: u64,
    contract: Contract,
    eos: Vec<u32>,
    suppressed: Vec<u32>,
    temperature: f32,
    top_k: usize,
    top_p: f32,
}

pub fn run(model: &Path) -> Result<(), Box<dyn std::error::Error>> {
    let renderer = Renderer::load(model)?;
    let mut input = io::stdin().lock();
    let mut output = io::stdout().lock();
    let trial: Trial =
        serde_json::from_slice(&protocol::read_frame(&mut input)?.ok_or("missing trial")?)?;
    let mut envelope = trial.contract.compile(renderer.tokenizer(), false)?;
    envelope.set_terminals(trial.eos.into_iter());
    let mut sampling = Sampling {
        rng: Rng::new(trial.seed),
        envelope,
        constraint: None,
        temperature: trial.temperature,
        top_k: trial.top_k,
        top_p: trial.top_p,
        suppressed: trial.suppressed,
    };
    while let Some(frame) = protocol::read_frame(&mut input)? {
        if frame.len() != 262144 * 4 {
            return Err("invalid reference vocabulary".into());
        }
        let logits: Vec<f32> = frame
            .chunks_exact(4)
            .map(|bytes| f32::from_le_bytes(bytes.try_into().unwrap()))
            .collect();
        let token = sampling.sample(&logits)?;
        protocol::write_frame(&mut output, &token.to_le_bytes())?;
    }
    Ok(())
}
