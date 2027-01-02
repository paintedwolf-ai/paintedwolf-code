use super::*;
use crate::sampler::Sampling;
use serde_json::{Value, json};
use std::io::Cursor;

struct NoDevice;
impl Backend for NoDevice {
    fn plan(_: &std::path::Path, context: usize, chunk: usize) -> Result<crate::resources::Plan> {
        crate::resources::Plan::for_model(
            crate::profile::E4B,
            3 << 30,
            2 << 30,
            context,
            chunk,
            false,
        )
    }
    fn forward(&mut self, _: &[u32], _: Option<&mut Sampling>) -> Result<Option<u32>> {
        panic!("unexpected device work")
    }
    fn reset(&mut self) -> Result<()> {
        Ok(())
    }
    fn save_prefix(&mut self) -> Result<()> {
        Ok(())
    }
    fn restore_prefix(&mut self) -> Result<bool> {
        Ok(true)
    }
    fn clear_prefix(&mut self) -> Result<()> {
        Ok(())
    }
}

fn identity() -> Identity {
    Identity {
        artifact_id: "a".repeat(64),
        backend: "fixture",
        physical_device: wire::PhysicalDevice::AppleSilicon,
    }
}

fn frames(commands: &[Value]) -> Vec<u8> {
    let mut output = Vec::new();
    for command in commands {
        protocol::write_frame(&mut output, &serde_json::to_vec(command).unwrap()).unwrap();
    }
    output
}

#[test]
fn hello_and_shutdown_do_not_load_or_probe_the_model() {
    let mut runner = Runner::new(
        PathBuf::new(),
        identity(),
        |_: &Path, _, _, _| -> Result<NoDevice> { panic!("unexpected load") },
    )
    .unwrap();
    let input = frames(&[
        json!({"version":3,"id":1,"command":{"method":"hello"}}),
        json!({"version":3,"id":2,"command":{"method":"advance","request_id":1}}),
        json!({"version":3,"id":3,"command":{"method":"shutdown"}}),
    ]);
    let mut output = Vec::new();
    runner.serve(Cursor::new(input), &mut output).unwrap();
    let mut output = Cursor::new(output);
    let hello: Value =
        serde_json::from_slice(&protocol::read_frame(&mut output).unwrap().unwrap()).unwrap();
    assert_eq!(hello["result"]["physical_device"]["kind"], "apple_silicon");
    let error: Value =
        serde_json::from_slice(&protocol::read_frame(&mut output).unwrap().unwrap()).unwrap();
    assert_eq!(error["status"], "error");
    assert_eq!(error["id"], 2);
    let shutdown: Value =
        serde_json::from_slice(&protocol::read_frame(&mut output).unwrap().unwrap()).unwrap();
    assert_eq!(shutdown["result"]["kind"], "shutdown");
    assert!(protocol::read_frame(&mut output).unwrap().is_none());
}

#[test]
fn malformed_version_sequence_and_fields_close_the_connection() {
    for envelope in [
        json!({"version":2,"id":1,"command":{"method":"hello"}}),
        json!({"version":3,"id":0,"command":{"method":"hello"}}),
        json!({"version":3,"id":1,"command":{"method":"hello","extra":true}}),
        json!({"version":3,"id":1,"command":{"method":"hello"},"extra":true}),
    ] {
        let mut runner =
            Runner::new(PathBuf::new(), identity(), |_: &Path, _, _, _| Ok(NoDevice)).unwrap();
        assert!(
            runner
                .serve(Cursor::new(frames(&[envelope])), Vec::new())
                .is_err()
        );
    }
    let duplicate = json!({"version":3,"id":1,"command":{"method":"hello"}});
    let mut runner =
        Runner::new(PathBuf::new(), identity(), |_: &Path, _, _, _| Ok(NoDevice)).unwrap();
    assert!(
        runner
            .serve(
                Cursor::new(frames(&[duplicate.clone(), duplicate])),
                Vec::new()
            )
            .is_err()
    );
}

#[test]
fn resource_inspection_and_rejection_precede_model_loading() {
    let mut runner = Runner::new(
        PathBuf::new(),
        identity(),
        |_: &Path, _, _, _| -> Result<NoDevice> { panic!("unreserved model load") },
    )
    .unwrap();
    let mut output = Vec::new();
    runner.serve(Cursor::new(frames(&[
        json!({"version":3,"id":1,"command":{"method":"inspect","context_tokens":4096,"prefill_chunk":128}}),
        // Device budget alone too small (host budget generous).
        json!({"version":3,"id":2,"command":{"method":"load","context_tokens":4096,"prefill_chunk":128,"device_budget_bytes":1,"host_budget_bytes":u64::MAX}}),
        // Host budget alone too small (device budget generous).
        json!({"version":3,"id":3,"command":{"method":"load","context_tokens":4096,"prefill_chunk":128,"device_budget_bytes":u64::MAX,"host_budget_bytes":1}}),
    ])), &mut output).unwrap();
    let mut output = Cursor::new(output);
    let plan: Value =
        serde_json::from_slice(&protocol::read_frame(&mut output).unwrap().unwrap()).unwrap();
    assert!(
        plan["result"]["plan"]["device_reservation_bytes"]
            .as_u64()
            .unwrap()
            > 3 << 30
    );
    let device_rejection: Value =
        serde_json::from_slice(&protocol::read_frame(&mut output).unwrap().unwrap()).unwrap();
    assert_eq!(device_rejection["id"], 2);
    assert_eq!(device_rejection["code"], "capacity");
    let host_rejection: Value =
        serde_json::from_slice(&protocol::read_frame(&mut output).unwrap().unwrap()).unwrap();
    assert_eq!(host_rejection["id"], 3);
    assert_eq!(host_rejection["code"], "capacity");
}

#[test]
fn preparation_wire_is_bounded_to_tokens_and_explicit_lifecycle() {
    let valid = json!({"method":"prepare","request":{"request_id":1,"prompt_tokens":[2,5]}});
    assert!(serde_json::from_value::<Command>(valid.clone()).is_ok());
    for field in ["max_new_tokens", "temperature", "output_schema"] {
        let mut invalid = valid.clone();
        invalid["request"][field] = json!(1);
        assert!(serde_json::from_value::<Command>(invalid).is_err());
    }
    for method in ["advance_preparation", "cancel_preparation"] {
        assert!(serde_json::from_value::<Command>(json!({"method":method,"request_id":1})).is_ok());
        assert!(serde_json::from_value::<Command>(json!({"method":method})).is_err());
    }
}

#[test]
fn begin_requires_explicit_output_contract() {
    let mut command = json!({"method":"begin","request":{"request_id":1,"prompt_tokens":[2,200],"max_new_tokens":4,"temperature":0,"top_p":1,"top_k":0,"seed":0,"checkpoint_tokens":0}});
    assert!(serde_json::from_value::<Command>(command.clone()).is_err());
    command["request"]["output_contract"] = json!({"allowed_tools":[]});
    assert!(serde_json::from_value::<Command>(command).is_ok());
}
