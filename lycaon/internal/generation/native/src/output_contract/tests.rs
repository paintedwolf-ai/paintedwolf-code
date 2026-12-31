use super::*;
use crate::sampler::Rng;
use crate::sampler::Sampling;
use tokenizers::{AddedToken, decoders::fuse::Fuse, models::bpe::BPE};

fn tokenizer() -> Tokenizer {
    let mut vocab: tokenizers::models::bpe::Vocab = (0u8..=127)
        .map(|byte| ((byte as char).to_string(), 200 + u32::from(byte)))
        .collect();
    vocab.insert("<|channel>".into(), 100);
    vocab.insert("<|tool_call>".into(), 48);
    let mut tokenizer = Tokenizer::new(
        BPE::builder()
            .vocab_and_merges(vocab, vec![])
            .build()
            .unwrap(),
    );
    tokenizer.with_decoder(Some(Fuse::new()));
    tokenizer
        .add_special_tokens([
            AddedToken::from("<|channel>", true),
            AddedToken::from("<|tool_call>", true),
        ])
        .unwrap();
    tokenizer
}

fn sampling(envelope: Envelope) -> Sampling {
    Sampling {
        suppressed: Vec::new(),
        temperature: 0.0,
        top_p: 1.0,
        top_k: 0,
        rng: Rng::new(4),
        constraint: None,
        envelope,
    }
}

#[test]
fn every_state_excludes_unmatched_controls_and_open_envelope_eos() {
    let cases = [
        (vec![], vec![1, 48, 52, 100, 106]),
        (vec![100], vec![200]),
        (vec![100, 200], vec![201]),
        (vec![100, 200, 201], vec![52, 101]),
        (vec![48], vec![300]),
        (vec![48, 300], vec![301]),
        (vec![48, 300, 301], vec![49, 52]),
        (vec![48, 300, 301, 52], vec![52]),
    ];
    let controls = [
        0, 1, 2, 3, 4, 46, 47, 48, 49, 50, 51, 52, 98, 100, 101, 105, 106,
    ];
    for (prefix, allowed) in cases {
        let mut envelope = Envelope::fixture();
        for token in prefix {
            envelope.consume(token).unwrap();
        }
        let logits = vec![0.0; 512];
        let mut candidates = envelope.candidates(&logits);
        let mut actual = Vec::new();
        while let Some((token, _)) = candidates.next() {
            actual.push(token);
            assert_eq!(candidates.len(), candidates.clone().count());
        }
        assert_eq!(candidates.len(), 0);
        for token in controls {
            assert_eq!(
                actual.contains(&token),
                allowed.contains(&token),
                "{:?}: {token}",
                envelope.state
            );
        }
        for token in &allowed {
            assert!(actual.contains(token));
        }
        if matches!(
            envelope.state,
            State::ThoughtHeader(_) | State::ToolHeader(_)
        ) {
            assert_eq!(actual, allowed);
        } else {
            assert!(actual.contains(&400));
        }
    }
}

#[test]
fn sampling_masks_orphan_close_without_an_extra_forward_or_dense_mask() {
    let mut sampling = sampling(Envelope::fixture());
    let mut logits = vec![f32::NEG_INFINITY; 512];
    logits[101] = 100.0;
    logits[400] = 2.0;
    assert_eq!(sampling.sample(&logits).unwrap(), 400);
    for token in [100, 200, 201, 101, 48, 300, 301, 52, 400, 52, 49] {
        logits.fill(f32::NEG_INFINITY);
        logits[token] = 1.0;
        assert_eq!(sampling.sample(&logits).unwrap(), token as u32);
    }
    assert!(sampling.envelope.complete());
    logits.fill(f32::NEG_INFINITY);
    logits[101] = 1.0;
    assert!(sampling.sample(&logits).is_err());
}

#[test]
fn schema_mask_and_envelope_support_intersect() {
    let env = llguidance::toktrie::ApproximateTokEnv::single_byte_env();
    let grammars = crate::constraints::Grammars::from_environment(env).unwrap();

    let mut logits = vec![0.0; 256];
    // Use an ordinary byte ('a' = 97) that the envelope allows in State::Structured,
    // so only the schema mask can forbid it.
    logits[usize::from(b'a')] = 1000.0;
    logits[usize::from(b'{')] = 2.0;

    // Accepted control without schema constraint: ordinary high-logit 'a' is selected.
    let mut unconstrained_env = Envelope::fixture();
    unconstrained_env.state = State::Structured;
    let mut unconstrained = sampling(unconstrained_env);
    assert_eq!(unconstrained.sample(&logits).unwrap(), u32::from(b'a'));

    // With object schema constraint: schema mask independently forbids 'a' and selects '{'.
    let mut envelope = Envelope::fixture();
    envelope.state = State::Structured;
    let mut sampling = sampling(envelope);
    sampling.constraint = Some(
        grammars
            .create(&serde_json::json!({"type":"object"}))
            .unwrap(),
    );
    assert_eq!(sampling.sample(&logits).unwrap(), u32::from(b'{'));
}

#[test]
fn contracts_preserve_exact_names_and_canonical_header_bytes() {
    let tokenizer = tokenizer();
    let contract = Contract {
        allow_thought: true,
        allowed_tools: vec!["read".into(), "read_file".into()],
    };
    let mut envelope = contract.compile(&tokenizer, false).unwrap();
    envelope.consume(100).unwrap();
    let tokens = headers::encode(&tokenizer, 100, "thought\n").unwrap();
    for token in tokens {
        envelope.consume(token).unwrap();
    }
    envelope.consume(101).unwrap();
    envelope.consume(48).unwrap();
    let tokens = headers::encode(&tokenizer, 48, "call:read_file{").unwrap();
    for token in tokens {
        envelope.consume(token).unwrap();
    }
    assert_eq!(envelope.state, State::ToolBody);
    assert!(contract.compile(&tokenizer, true).is_err());
    let plain = Contract::default().compile(&tokenizer, false).unwrap();
    assert!(!plain.allowed(48));
    assert!(plain.allowed(52));
    assert!(!plain.allowed(100));
}

#[test]
fn contract_bounds_and_call_limits_are_enforced() {
    for names in [
        vec!["".into()],
        vec!["read".into(), "read".into()],
        vec![" read".into()],
        vec!["r{e".into()],
        vec!["r\ne".into()],
        vec!["x".repeat(257)],
        vec!["x".into(); 513],
    ] {
        assert!(
            Contract {
                allow_thought: true,
                allowed_tools: names
            }
            .validate(false)
            .is_err()
        );
    }
    let names = (0..512)
        .map(|index| format!("{index}{}", "x".repeat(200)))
        .collect();
    assert!(
        Contract {
            allow_thought: true,
            allowed_tools: names
        }
        .validate(false)
        .is_err()
    );
    let mut envelope = Envelope::fixture();
    for _ in 0..64 {
        for token in [48, 300, 301, 49] {
            envelope.consume(token).unwrap();
        }
    }
    assert!(!envelope.allowed(48));
    assert!(envelope.allowed(100));
    assert!(Envelope::fixture().allowed(48));
    assert!(serde_json::from_str::<Contract>("{}").is_err());
    assert!(serde_json::from_str::<Contract>(r#"{"allowed_tools":[],"other":true}"#).is_err());
}

#[test]
fn only_declared_terminal_ids_are_available() {
    let mut envelope = Envelope::fixture();
    envelope.set_terminals([1].into_iter());
    assert!(envelope.allowed(1));
    assert!(!envelope.allowed(50));
    assert!(!envelope.allowed(106));
    for token in [100, 200, 201] {
        envelope.consume(token).unwrap();
    }
    assert!(!envelope.allowed(1));
    envelope.consume(101).unwrap();
    assert!(envelope.allowed(1));
}

#[test]
fn maximum_catalog_and_output_length_keep_bounded_header_storage() {
    let names = (0..512)
        .map(|index| format!("{index:03}{}", "x".repeat(125)))
        .collect();
    let mut envelope = Contract {
        allow_thought: true,
        allowed_tools: names,
    }
    .compile(&tokenizer(), false)
    .unwrap();
    let bytes = envelope.storage_bytes();
    assert!(bytes <= HOST_BYTES as usize);
    for _ in 0..4096 {
        envelope.consume(400).unwrap();
    }
    assert_eq!(envelope.storage_bytes(), bytes);
    let logits = vec![1.0; 262144];
    envelope.consume(100).unwrap();
    assert_eq!(envelope.candidates(&logits).count(), 1);
}

#[test]
fn rejected_header_diagnostics_do_not_expose_ordinary_tokens() {
    let mut envelope = Envelope::fixture();
    envelope.consume(100).unwrap();
    let ordinary = envelope.consume(123456).unwrap_err();
    assert!(
        matches!(
            ordinary,
            Error::InvalidOutputToken {
                kind: crate::error::InvalidOutputToken::NonControl,
                ..
            }
        ),
        "{ordinary}"
    );
    assert!(!ordinary.to_string().contains("123456"));
    let control = envelope.consume(101).unwrap_err();
    assert!(
        matches!(
            control,
            Error::InvalidOutputToken {
                kind: crate::error::InvalidOutputToken::Control(101),
                ..
            }
        ),
        "{control}"
    );
}

#[test]
fn candidate_size_is_exact_for_short_vocabularies_and_sparse_headers() {
    for prefix in [vec![], vec![100], vec![100, 200], vec![48], vec![48, 300]] {
        let mut envelope = Envelope::fixture();
        for token in prefix {
            envelope.consume(token).unwrap();
        }
        for length in [0, 1, 53, 101, 200, 201, 300, 301, 512] {
            let logits = vec![1.0; length];
            let mut candidates = envelope.candidates(&logits);
            assert_eq!(
                candidates.size_hint(),
                (candidates.clone().count(), Some(candidates.clone().count()))
            );
            while candidates.next().is_some() {
                assert_eq!(candidates.len(), candidates.clone().count());
            }
            assert_eq!(candidates.len(), 0);
            assert_eq!(candidates.next(), None);
        }
    }
}

#[test]
fn tool_response_handoff_requires_a_completed_call() {
    let mut envelope = Envelope::fixture();
    assert!(envelope.allowed(1));
    assert!(envelope.allowed(106));
    assert!(!envelope.allowed(50));
    for token in [48, 300, 301, 49] {
        envelope.consume(token).unwrap();
    }
    assert!(envelope.allowed(50));
    envelope.state = State::Structured;
    assert!(!envelope.allowed(50));
    assert!(envelope.allowed(1));
    assert!(envelope.allowed(106));
    envelope.state = State::Text;
    envelope.set_terminals([1, 106].into_iter());
    assert!(!envelope.allowed(50));
}
