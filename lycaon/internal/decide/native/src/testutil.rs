//! Helpers shared by the unit tests: a scratch directory and a tokenizer small enough to read.

use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};

use serde_json::json;

/// A fresh, empty directory under the system temp dir, removed again when dropped.
///
/// Tests run in parallel, so the name carries a per-process counter as well as `name`: two tests
/// asking for the same `name` never share a directory.
pub(crate) struct ScratchDir(PathBuf);

impl Drop for ScratchDir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

impl std::ops::Deref for ScratchDir {
    type Target = Path;
    fn deref(&self) -> &Path {
        &self.0
    }
}

impl AsRef<Path> for ScratchDir {
    fn as_ref(&self) -> &Path {
        &self.0
    }
}

pub(crate) fn scratch_dir(name: &str) -> ScratchDir {
    static NEXT: AtomicUsize = AtomicUsize::new(0);
    let n = NEXT.fetch_add(1, Ordering::Relaxed);
    let dir = std::env::temp_dir().join(format!("bialy-test-{}-{n}-{name}", std::process::id()));
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).expect("creating a scratch dir");
    ScratchDir(dir)
}

/// Every word the tiny tokenizer knows, in id order; the four specials come first.
pub(crate) const TINY_VOCAB: &[&str] = &[
    "[PAD]",
    "[CLS]",
    "[SEP]",
    "[MASK]",
    "[UNK]",
    "choice",
    "score",
    "noul",
    "question",
    ":",
    "pick",
    "one",
    "level",
    "a",
    "b",
    "c",
    "hello",
    "world",
    "yes",
    "no",
    "the",
    "statement",
    "holds",
    "does",
    "not",
    "true",
    "false",
];

/// The id the tiny tokenizer gives `word`.
pub(crate) fn tiny_id(word: &str) -> u32 {
    TINY_VOCAB
        .iter()
        .position(|w| *w == word)
        .unwrap_or_else(|| panic!("{word:?} is not in TINY_VOCAB")) as u32
}

/// A whitespace `WordLevel` tokenizer: one token per word, `[UNK]` for anything else.
///
/// `truncate_to` adds a truncation rule to the file, to check the loader clears it.
pub(crate) fn tiny_tokenizer_json(truncate_to: Option<usize>) -> String {
    let vocab: serde_json::Map<String, serde_json::Value> =
        TINY_VOCAB.iter().enumerate().map(|(i, w)| (w.to_string(), json!(i))).collect();
    let added: Vec<_> = TINY_VOCAB[..4]
        .iter()
        .enumerate()
        .map(|(i, w)| {
            json!({"id": i, "content": w, "single_word": false, "lstrip": false, "rstrip": false,
                   "normalized": false, "special": true})
        })
        .collect();
    let truncation = truncate_to.map(
        |n| json!({"direction": "Right", "max_length": n, "strategy": "LongestFirst", "stride": 0}),
    );
    json!({
        "version": "1.0",
        "truncation": truncation,
        "padding": null,
        "added_tokens": added,
        "normalizer": null,
        "pre_tokenizer": {"type": "Whitespace"},
        "post_processor": null,
        "decoder": null,
        "model": {"type": "WordLevel", "vocab": vocab, "unk_token": "[UNK]"},
    })
    .to_string()
}

/// Write the tiny tokenizer into `dir` and return its path.
pub(crate) fn write_tiny_tokenizer(dir: &Path, truncate_to: Option<usize>) -> PathBuf {
    let path = dir.join("tokenizer.json");
    std::fs::write(&path, tiny_tokenizer_json(truncate_to)).expect("writing tokenizer.json");
    path
}

/// The tiny tokenizer, loaded the way a checkpoint's would be, without touching the disk.
pub(crate) fn tiny_tokenizer() -> (tokenizers::Tokenizer, crate::tokenizer::SpecialTokens) {
    let tok: tokenizers::Tokenizer =
        tiny_tokenizer_json(None).parse().expect("parsing the tiny tokenizer");
    crate::tokenizer::prepare(tok, &serde_json::Value::Null, "tiny tokenizer")
        .expect("preparing the tiny tokenizer")
}

/// Write a complete, randomly initialised checkpoint small enough to build in milliseconds.
pub(crate) fn write_tiny_checkpoint(dir: &Path) {
    let enc_cfg = write_tiny_checkpoint_config(dir);
    let weights = crate::model::random_weights(&enc_cfg, 1).expect("initialising weights");
    candle_core::safetensors::save(&weights, dir.join("model.safetensors")).expect("weights");
}

fn write_tiny_checkpoint_config(dir: &Path) -> crate::modernbert::Config {
    let enc = json!({
        "model_type": "modernbert", "vocab_size": TINY_VOCAB.len(), "hidden_size": 16,
        "num_hidden_layers": 2, "num_attention_heads": 2, "intermediate_size": 32,
        "max_position_embeddings": 64, "global_attn_every_n_layers": 2, "local_attention": 8,
    });
    let agent = json!({"encoder": "tiny", "head_layers": 1, "max_len": 64, "head_max_len": 32});

    std::fs::create_dir_all(dir.join("encoder")).expect("creating encoder/");
    std::fs::create_dir_all(dir.join("tokenizer")).expect("creating tokenizer/");
    std::fs::write(dir.join("encoder/config.json"), enc.to_string()).expect("encoder config");
    std::fs::write(dir.join("rl_agent_config.json"), agent.to_string()).expect("agent config");
    write_tiny_tokenizer(&dir.join("tokenizer"), None);

    crate::config::load_encoder_config(&dir.join("encoder/config.json"))
        .expect("the tiny encoder config is valid")
}

/// Write a reproducible checkpoint and rank head for CPU and accelerator parity.
#[cfg(feature = "mlx")]
pub(crate) fn write_tiny_parity_checkpoint(dir: &Path) -> PathBuf {
    let enc_cfg = write_tiny_checkpoint_config(dir);
    let template = crate::model::random_weights(&enc_cfg, 1).expect("building tensor shapes");
    let weights = parity_weights(&template, 1);
    candle_core::safetensors::save(&weights, dir.join("model.safetensors"))
        .expect("parity weights");

    let head = parity_weights(&crate::model::head_tensors(&template), 2);
    write_tiny_head_tensors(dir, "rank", "tiny", &head)
}

#[cfg(feature = "mlx")]
fn parity_weights(
    template: &std::collections::HashMap<String, candle_core::Tensor>,
    mut sequence: u32,
) -> std::collections::HashMap<String, candle_core::Tensor> {
    use candle_core::{Device, Tensor};

    let mut names: Vec<_> = template.keys().collect();
    names.sort();
    names
        .into_iter()
        .map(|name| {
            let shape = template[name].shape();
            let values = if shape.rank() == 1 && name.ends_with(".weight") {
                vec![1.0; shape.elem_count()]
            } else {
                let fan_in = shape.dims().last().copied().unwrap_or(1) as f32;
                let scale = 1.0 / fan_in.sqrt();
                // Use the same asymmetric coefficients on every host and test run.
                (0..shape.elem_count())
                    .map(|_| {
                        sequence = sequence.wrapping_mul(1_664_525).wrapping_add(1_013_904_223);
                        let unit = ((sequence >> 16) as f32 / 32768.0) - 1.0;
                        unit * scale
                    })
                    .collect()
            };
            let tensor = Tensor::from_vec(values, shape.clone(), &Device::Cpu)
                .expect("building parity tensor");
            (name.clone(), tensor)
        })
        .collect()
}

/// Write `tensors` (f32) as a safetensors file with `meta` in its header, as the trainers do.
pub(crate) fn write_safetensors(
    path: &Path,
    tensors: &std::collections::HashMap<String, candle_core::Tensor>,
    meta: Option<&std::collections::HashMap<String, String>>,
) {
    let mut names: Vec<&String> = tensors.keys().collect();
    names.sort();
    let mut header = serde_json::Map::new();
    if let Some(meta) = meta {
        header.insert("__metadata__".into(), json!(meta));
    }
    let mut data = Vec::new();
    for name in names {
        let t = &tensors[name];
        let values = t.flatten_all().unwrap().to_vec1::<f32>().unwrap();
        let start = data.len();
        for v in values {
            data.extend_from_slice(&v.to_le_bytes());
        }
        header.insert(
            name.clone(),
            json!({"dtype": "F32", "shape": t.dims(), "data_offsets": [start, data.len()]}),
        );
    }
    let header = serde_json::to_vec(&serde_json::Value::Object(header)).unwrap();
    let mut out = Vec::with_capacity(8 + header.len() + data.len());
    out.extend_from_slice(&(header.len() as u64).to_le_bytes());
    out.extend_from_slice(&header);
    out.extend_from_slice(&data);
    std::fs::write(path, out).expect("writing safetensors");
}

/// Write a head file over the tiny checkpoint in `dir`, with fresh random head weights, and
/// return its path. `backbone` is what the file claims it was trained on.
pub(crate) fn write_tiny_head(dir: &Path, label: &str, backbone: &str) -> PathBuf {
    let enc_cfg = crate::config::load_encoder_config(&dir.join("encoder/config.json"))
        .expect("the tiny encoder config is valid");
    let weights = crate::model::random_weights(&enc_cfg, 1).expect("initialising weights");
    write_tiny_head_tensors(dir, label, backbone, &crate::model::head_tensors(&weights))
}

fn write_tiny_head_tensors(
    dir: &Path,
    label: &str,
    backbone: &str,
    tensors: &std::collections::HashMap<String, candle_core::Tensor>,
) -> PathBuf {
    let meta: std::collections::HashMap<String, String> = [
        (crate::heads::META_BACKBONE, backbone),
        (crate::heads::META_LABEL, label),
        (crate::heads::META_MODEL, "tiny/model"),
    ]
    .into_iter()
    .map(|(k, v)| (k.to_string(), v.to_string()))
    .collect();
    let path = dir.join(format!("{label}.safetensors"));
    write_safetensors(&path, tensors, Some(&meta));
    path
}

/// Assert `other` answers what the CPU reference answers, within `tolerance`, on every question
/// type and on ranking with a loaded head file. Both engines load the tiny checkpoint in `dir`
/// and the head file `head` as `code-rank`.
pub(crate) fn assert_agrees_with_cpu(
    dir: &Path,
    head: &Path,
    other: &crate::engine::Engine,
    tolerance: f32,
) {
    use crate::engine::{Answer, Engine, EngineOptions, HEAD_CODE_RANK, HEAD_TURN_LOAD};
    use crate::question::Question;
    use indexmap::IndexMap;

    let reference = Engine::load(&EngineOptions {
        model_dir: dir.to_path_buf(),
        device: crate::device::DeviceChoice::Cpu,
        dtype: "f32".into(),
        heads: vec![(HEAD_CODE_RANK.to_string(), head.to_path_buf())],
        ..Default::default()
    })
    .expect("loading the CPU reference");
    let questions: IndexMap<String, Question> = [
        (
            "pick".to_string(),
            Question::choice("pick one")
                .bare_option("alpha")
                .bare_option("beta")
                .bare_option("gamma")
                .into(),
        ),
        ("tools".to_string(), Question::multi("which?").bare_option("a").bare_option("b").into()),
        ("level".to_string(), Question::score("how much").level("a").level("b").level("c").into()),
        ("yes".to_string(), Question::noul("the statement holds").into()),
    ]
    .into_iter()
    .collect();
    let values = |answer: &Answer| -> Vec<f32> {
        let mut v: Vec<f32> = answer.probabilities.iter().flatten().map(|(_, p)| *p).collect();
        v.extend(answer.distribution.iter().flatten());
        v.extend(answer.noul);
        v.extend(answer.score);
        v
    };
    let device = &other.identity().device;
    let state = serde_json::Value::String("hello world of tiny tokens".into());
    let a = reference.decide(HEAD_CODE_RANK, &state, &questions).unwrap();
    let b = other.decide(HEAD_CODE_RANK, &state, &questions).unwrap();
    for (id, x) in &a {
        for (p, q) in values(x).iter().zip(values(&b[id])) {
            assert!((p - q).abs() < tolerance, "{id}: cpu {p} vs {device} {q}");
        }
    }
    let candidates = ["config.go".to_string(), "README.md".to_string(), "hello world".to_string()];
    let ra = reference.rank(HEAD_CODE_RANK, "find the config loader", &candidates).unwrap();
    let rb = other.rank(HEAD_CODE_RANK, "find the config loader", &candidates).unwrap();
    assert_eq!(ra.len(), rb.len());
    for (x, y) in ra.iter().zip(&rb) {
        assert!((x - y).abs() < tolerance, "rank: cpu {x} vs {device} {y}");
    }
    assert!(other.decide(HEAD_TURN_LOAD, &state, &questions).is_err(), "unloaded head answered");
}
