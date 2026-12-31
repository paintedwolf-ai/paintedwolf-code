//! The inference engine: one resident backbone, one head per method.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

use indexmap::IndexMap;
use serde::Serialize;
use serde_json::Value;

use crate::calibration::{Calibration, confidence_from_probs, round4, softmax};
use crate::checkpoint::Checkpoint;
use crate::config::{AgentConfig, load_encoder_config};
use crate::device::{DeviceChoice, Selected};
use crate::error::{Error, Result};
use crate::heads;
use crate::modernbert;
use crate::pyjson;
use crate::question::{QType, Question};
use crate::runtime::{LoadSpec, Runtime, RuntimeHead};
use crate::sequence::{Encoder, Item};
use crate::tokenizer::SpecialTokens;

/// Default batch size, bounding padding across candidate rows.
pub const DEFAULT_MAX_ROWS: usize = 32;

/// The head catalog the host also reads: every head a shared backbone can serve.
const HEAD_CATALOG: &str =
    include_str!("../../../../config/packs/painted-wolf/platform/host/decision-heads.json");

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct HeadCatalog {
    version: u32,
    heads: Vec<HeadEntry>,
}

#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct HeadEntry {
    name: String,
    #[allow(dead_code)]
    summary: String,
}

/// The heads a shared backbone can serve, by the names requests use, in catalog order.
pub fn head_names() -> &'static [&'static str] {
    static NAMES: std::sync::OnceLock<Vec<&'static str>> = std::sync::OnceLock::new();
    NAMES.get_or_init(|| {
        let catalog: HeadCatalog =
            serde_json::from_str(HEAD_CATALOG).expect("decision-heads.json parses");
        assert_eq!(catalog.version, 1, "decision-heads.json version");
        catalog.heads.into_iter().map(|head| &*Box::leak(head.name.into_boxed_str())).collect()
    })
}
/// Turn decisions: which loadable tools a request needs and the turn kind.
pub const HEAD_TURN_LOAD: &str = "turn-load";
/// Unit ranking: skill cards and loadable tool schemas against a request.
pub const HEAD_UNIT_RANK: &str = "unit-rank";
/// Code ranking: files, definitions, symbols, search hits.
pub const HEAD_CODE_RANK: &str = "code-rank";
/// Web ranking: fetched pages and search snippets.
pub const HEAD_WEB_RANK: &str = "web-rank";
/// Optional continuation detail ranking.
pub const HEAD_RETENTION: &str = "retention";

/// Ranking text shared with the trainers under `scripts/bialy/`.
const RANK_RUBRIC: &str = include_str!("../../../../../scripts/bialy/rank-rubric.json");

/// Candidates in one reference batch: one rerank chunk.
pub const REFERENCE_CANDIDATES: usize = 16;
/// Timed runs of the reference batch; the median counts.
const REFERENCE_RUNS: usize = 3;
/// The task the reference batch ranks against.
pub const REFERENCE_TASK: &str =
    "Where does project search blend the decision engine's relevance into its hits?";

#[derive(serde::Deserialize)]
struct RankRubric {
    instructions: String,
    levels: Vec<String>,
}

/// The question every candidate is scored on.
pub fn rank_question() -> Question {
    let rubric: RankRubric =
        serde_json::from_str(RANK_RUBRIC).expect("scripts/bialy/rank-rubric.json is valid");
    let mut q = Question::score(rubric.instructions);
    for level in rubric.levels {
        q = q.level(level);
    }
    q.into()
}

/// The state text a candidate is scored from.
pub fn rank_state(task: &str, candidate: &str) -> String {
    format!("Task: {task}\n\nCandidate:\n{candidate}")
}

/// Code-search candidates of the length real ranking sites send.
pub fn reference_candidates(n: usize) -> Vec<String> {
    (0..n)
        .map(|i| {
            format!(
                "File: internal/search/code_executor_{i}.go (go)\nSymbol: rerankHits (function)\n\
                 func (e *CodeExecutor) rerankHits(ctx context.Context, terms []string, hits []Hit) []Hit\n\
                 Doc: rerankHits blends the engine's relevance into the lexical order of the top hits."
            )
        })
        .collect()
}

/// How to load an engine.
#[derive(Clone, Debug, Default)]
pub struct EngineOptions {
    /// The checkpoint directory.
    pub model_dir: PathBuf,
    /// How the host names the checkpoint in receipts; the encoder id when empty.
    pub model_id: String,
    pub device: DeviceChoice,
    /// Head files by name (`turn-load`, `unit-rank`, `code-rank`, `web-rank`).
    pub heads: Vec<(String, PathBuf)>,
    /// Rows per forward pass; `0` means [`DEFAULT_MAX_ROWS`].
    pub max_rows: usize,
    pub memory: crate::memory::Limits,
    /// Force a precision: `f16` or `f32`. Empty picks the device's own.
    pub dtype: String,
    /// Token budget for a question head (instructions plus every option); `0` keeps the
    /// checkpoint's own. A multi question over dozens of options needs more than the
    /// checkpoint's default, and the state gets what remains of `max_len`.
    pub head_max_len: usize,
    /// MLX's Metal library, when the runtime is MLX and the file is not beside the executable.
    pub metallib: Option<PathBuf>,
    /// Under `auto`, the slowest reference batch a device may take; `None` keeps the fastest
    /// device whatever its speed.
    pub qualify: Option<Duration>,
    /// Where device verdicts and compiled GPU kernels persist across launches.
    pub cache_dir: Option<PathBuf>,
    /// Under `auto`, measure each candidate in this executable's `probe` command, so a driver
    /// that crashes costs the candidate, not the engine. `None` measures in this process.
    pub probe_exe: Option<PathBuf>,
}

/// What the handshake reports about the loaded engine.
#[derive(Clone, Debug, Serialize, PartialEq)]
pub struct Identity {
    pub name: String,
    pub model: String,
    pub device: String,
    /// The GPU's own name, when the device is one.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub adapter: String,
    /// The loaded heads as `name=label` pairs; empty when only the checkpoint's own head
    /// loaded.
    pub head: String,
    /// The precision the model runs at: `f16` or `f32`.
    pub dtype: String,
    /// The reference batch's time on this device, when `auto` measured it.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub probe_ms: Option<f64>,
}

/// One typed answer, in the host's shape.
#[derive(Clone, Debug, Serialize, PartialEq)]
pub struct Answer {
    #[serde(rename = "type")]
    pub kind: QType,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub choice: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub probabilities: Option<IndexMap<String, f32>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub score: Option<f32>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub distribution: Option<Vec<f32>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub noul: Option<f32>,
    pub confidence: f32,
}

/// A checkpoint's files, read once and loadable onto any device.
pub(crate) struct Prepared {
    checkpoint: Checkpoint,
    config: AgentConfig,
    encoder: modernbert::Config,
    tokenizer: tokenizers::Tokenizer,
    special: SpecialTokens,
}

impl Prepared {
    pub(crate) fn read(model_dir: &Path) -> Result<Self> {
        let checkpoint = Checkpoint::from_dir(model_dir)?;
        let config = AgentConfig::load(&checkpoint.agent_config)?;
        let encoder = load_encoder_config(&checkpoint.encoder_config)?;
        let (tokenizer, special) =
            crate::tokenizer::load(&checkpoint.tokenizer, checkpoint.tokenizer_config.as_deref())?;
        Ok(Self { checkpoint, config, encoder, tokenizer, special })
    }

    /// The checkpoint's name in errors and cached verdicts.
    pub(crate) fn label(&self) -> &str {
        &self.checkpoint.label
    }
}

/// A loaded checkpoint with its heads, ready to answer.
pub struct Engine {
    runtime: Runtime,
    base: RuntimeHead,
    heads: HashMap<String, RuntimeHead>,
    labels: HashMap<String, String>,
    tool_encodings: HashMap<String, String>,
    encoder: Encoder,
    calibration: Calibration,
    identity: Identity,
    pub(crate) physical_device: crate::device::PhysicalDevice,
    max_rows: usize,
    memory: crate::memory::Limits,
}

impl std::fmt::Debug for Engine {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Engine")
            .field("identity", &self.identity)
            .field("max_rows", &self.max_rows)
            .finish()
    }
}

impl Engine {
    /// Load the checkpoint and every head file onto the chosen device; `auto` measures the
    /// candidates first.
    pub fn load(opts: &EngineOptions) -> Result<Self> {
        for (name, _) in &opts.heads {
            if !head_names().contains(&name.as_str()) {
                return Err(Error::Head(format!(
                    "{name:?} is not a head this engine serves; choose one of {:?}",
                    head_names()
                )));
            }
        }
        #[cfg(feature = "vulkan")]
        crate::vulkan::configure_cache(opts.cache_dir.as_deref());
        let prepared = Prepared::read(&opts.model_dir)?;
        match opts.device {
            DeviceChoice::Auto => crate::select::choose(&prepared, opts),
            choice => Self::on(&prepared, choice, opts),
        }
    }

    /// Load onto one explicit device.
    pub(crate) fn on(prepared: &Prepared, choice: DeviceChoice, opts: &EngineOptions) -> Result<Self> {
        Self::on_selected(prepared, choice.select()?, opts)
    }

    pub(crate) fn on_selected(
        prepared: &Prepared,
        selected: Selected,
        opts: &EngineOptions,
    ) -> Result<Self> {
        let spec = LoadSpec {
            checkpoint: &prepared.checkpoint,
            config: &prepared.config,
            encoder: &prepared.encoder,
            dtype: &opts.dtype,
            memory: opts.memory,
            #[cfg(feature = "mlx")]
            metallib: opts.metallib.as_deref(),
        };
        let (runtime, base) = Runtime::load(&selected, &spec)?;
        let config = &prepared.config;

        opts.memory.finish()?;
        let model_id =
            if opts.model_id.is_empty() { config.encoder.clone() } else { opts.model_id.clone() };
        let identity = Identity {
            name: "Bialy".to_string(),
            model: model_id,
            device: crate::device::describe(&selected),
            adapter: crate::device::adapter(&selected),
            head: String::new(),
            dtype: runtime.dtype_name().to_string(),
            probe_ms: None,
        };
        // State and framing tokens share the sequence budget with the head.
        let head_max_len = match opts.head_max_len {
            0 => config.head_max_len,
            n => n.min(config.max_len.saturating_sub(64)),
        };
        let mut engine = Self {
            runtime,
            base,
            heads: HashMap::new(),
            labels: HashMap::new(),
            tool_encodings: HashMap::new(),
            encoder: Encoder::new(
                prepared.tokenizer.clone(),
                prepared.special.clone(),
                config.max_len,
                head_max_len,
            ),
            calibration: Calibration::from_config(config),
            identity,
            physical_device: selected.physical_device(),
            max_rows: if opts.max_rows == 0 { DEFAULT_MAX_ROWS } else { opts.max_rows },
            memory: opts.memory,
        };
        engine.load_heads(prepared, &opts.heads)?;
        Ok(engine)
    }

    pub(crate) fn load_heads(
        &mut self,
        prepared: &Prepared,
        head_paths: &[(String, PathBuf)],
    ) -> Result<()> {
        let encoder = &prepared.config.encoder;
        for (name, path) in head_paths {
            let (label, head) = load_head(&self.runtime, path, encoder)?;
            let meta = heads::read_metadata_of(path)?;
            self.tool_encodings
                .insert(name.clone(), meta.tool_encoding.unwrap_or_else(|| "joint".into()));
            self.labels.insert(name.clone(), label);
            self.heads.insert(name.clone(), head);
        }
        self.identity.head = head_label(&self.labels);
        Ok(())
    }

    pub fn identity(&self) -> &Identity {
        &self.identity
    }

    pub(crate) fn record_probe(&mut self, elapsed: Duration) {
        self.identity.probe_ms = Some(millis(elapsed));
    }

    /// The head labels that loaded, by name.
    pub fn head_labels(&self) -> &HashMap<String, String> {
        &self.labels
    }

    pub fn validate_tool_encoding(&self, head: &str, independent: bool) -> Result<()> {
        if let Some(expected) = self.tool_encodings.get(head) {
            let actual = if independent { "independent" } else { "joint" };
            if expected != actual {
                return Err(Error::Head(format!("{head} was trained for {expected} tool options, received {actual}")));
            }
        }
        Ok(())
    }

    /// The head a request named. A bare checkpoint serves its own head everywhere; once
    /// trained heads are loaded, a head that did not load is refused rather than answered
    /// by the untrained one.
    fn head_for(&self, name: &str) -> Result<&RuntimeHead> {
        if !head_names().contains(&name) {
            return Err(Error::Protocol(format!(
                "unknown head {name:?}; choose one of {:?}",
                head_names()
            )));
        }
        if self.heads.is_empty() {
            return Ok(&self.base);
        }
        self.heads.get(name).ok_or_else(|| Error::HeadNotLoaded {
            name: name.to_string(), loaded: self.loaded_heads().into_iter().map(String::from).collect(),
        })
    }

    /// The names of the heads that loaded, in catalog order.
    fn loaded_heads(&self) -> Vec<&str> {
        head_names().iter().copied().filter(|name| self.heads.contains_key(*name)).collect()
    }

    /// Run one small batch so device kernels are compiled before the first real request.
    pub fn warm(&self) -> Result<()> {
        let candidates = vec!["File: warm.go\nSymbol: Warm (function)".to_string(); 2];
        self.rank_with(&self.base, "warm", &candidates).map(|_| ())
    }

    /// The median time of the reference batch after one untimed run, which absorbs kernel
    /// compilation.
    pub fn probe(&self) -> Result<Duration> {
        self.probe_within(None)
    }

    /// [`Engine::probe`], stopping at the first timed run slower than `ceiling`: a device
    /// that cannot win is not worth the remaining runs. That run's time is returned.
    pub fn probe_within(&self, ceiling: Option<Duration>) -> Result<Duration> {
        let candidates = reference_candidates(REFERENCE_CANDIDATES);
        self.rank_with(&self.base, REFERENCE_TASK, &candidates)?;
        let mut times = Vec::with_capacity(REFERENCE_RUNS);
        for _ in 0..REFERENCE_RUNS {
            let started = Instant::now();
            self.rank_with(&self.base, REFERENCE_TASK, &candidates)?;
            let elapsed = started.elapsed();
            if ceiling.is_some_and(|limit| elapsed > limit) {
                return Ok(elapsed);
            }
            times.push(elapsed);
        }
        times.sort();
        Ok(times[times.len() / 2])
    }

    /// Answer every question over one state in a single forward pass with the named head.
    pub fn decide(
        &self,
        head: &str,
        state: &Value,
        questions: &IndexMap<String, Question>,
    ) -> Result<IndexMap<String, Answer>> {
        if questions.is_empty() {
            return Ok(IndexMap::new());
        }
        let state_ids = self.encoder.encode_state(&pyjson::render(state))?;
        let items = questions
            .iter()
            .map(|(id, q)| self.encoder.build(&state_ids, id, q))
            .collect::<Result<Vec<_>>>()?;
        let rows = self.forward_rows(self.head_for(head)?, &items)?;
        let mut answers = IndexMap::with_capacity(questions.len());
        for ((id, q), (item, logits)) in questions.iter().zip(items.iter().zip(rows)) {
            answers.insert(id.clone(), self.decode(q.kind, item, &logits));
        }
        Ok(answers)
    }

    /// Score every candidate's relevance to `task` on the ranking rubric with the named head.
    pub fn rank(&self, head: &str, task: &str, candidates: &[String]) -> Result<Vec<f32>> {
        self.rank_with(self.head_for(head)?, task, candidates)
    }

    fn rank_with(&self, head: &RuntimeHead, task: &str, candidates: &[String]) -> Result<Vec<f32>> {
        if candidates.is_empty() {
            return Ok(Vec::new());
        }
        let question = rank_question();
        let mut items = Vec::with_capacity(candidates.len());
        for candidate in candidates {
            let state_ids = self.encoder.encode_state(&rank_state(task, candidate))?;
            items.push(self.encoder.build(&state_ids, "relevance", &question)?);
        }
        let rows = self.forward_rows(head, &items)?;
        Ok(items
            .iter()
            .zip(rows)
            .map(|(item, logits)| self.decode(QType::Score, item, &logits).score.unwrap_or(0.0))
            .collect())
    }

    /// The per-option logits of every item, forwarded in chunks of `max_rows`.
    fn forward_rows(&self, head: &RuntimeHead, items: &[Item]) -> Result<Vec<Vec<f32>>> {
        let mut rows = Vec::with_capacity(items.len());
        for chunk in items.chunks(self.max_rows) {
            let batch = self.encoder.collate(chunk);
            self.memory.begin()?;
            rows.extend(self.runtime.forward(head, &batch)?);
            self.memory.finish()?;
        }
        Ok(rows)
    }

    /// Turn one row of logits into the host's answer shape.
    fn decode(&self, kind: QType, item: &Item, logits: &[f32]) -> Answer {
        let k = item.markers.len();
        let scale = self.calibration.temperature(kind, k);
        let z: Vec<f32> = logits[..k].iter().map(|v| v / scale).collect();
        let p = softmax(&z);
        let confidence = round4(confidence_from_probs(&p, k));
        let mut answer = Answer {
            kind,
            choice: None,
            probabilities: None,
            score: None,
            distribution: None,
            noul: None,
            confidence,
        };
        match kind {
            QType::Multi => {
                // Every option is its own yes/no read from its marker; the calibrated logit
                // stands alone, so its sigmoid is the probability the option applies.
                let probs: Vec<f32> = z.iter().map(|v| 1.0 / (1.0 + (-v).exp())).collect();
                answer.probabilities = Some(
                    item.labels.iter().cloned().zip(probs.iter().map(|v| round4(*v))).collect(),
                );
                let certainty =
                    probs.iter().map(|p| p.max(1.0 - p)).sum::<f32>() / probs.len().max(1) as f32;
                answer.confidence = round4(certainty);
            }
            QType::Choice => {
                // The first of tied maxima.
                let choice = item
                    .labels
                    .iter()
                    .zip(&p)
                    .reduce(|best, cur| if cur.1 > best.1 { cur } else { best })
                    .map(|(label, _)| label.clone())
                    .unwrap_or_default();
                answer.choice = Some(choice);
                answer.probabilities =
                    Some(item.labels.iter().cloned().zip(p.iter().map(|v| round4(*v))).collect());
            }
            QType::Score => {
                let score = p.iter().enumerate().map(|(i, v)| i as f32 * v).sum::<f32>();
                answer.score = Some(round4(score));
                answer.distribution = Some(p.iter().map(|v| round4(*v)).collect());
            }
            QType::Noul => {
                let noul = p.get(1).copied().unwrap_or(0.0);
                answer.noul = Some(round4(noul));
                answer.confidence = round4(noul.max(1.0 - noul));
            }
        }
        answer
    }
}

/// Milliseconds to one decimal place.
pub(crate) fn millis(d: Duration) -> f64 {
    (d.as_secs_f64() * 10_000.0).round() / 10.0
}

/// Load one head file, refusing one trained on another backbone.
fn load_head(runtime: &Runtime, path: &Path, backbone: &str) -> Result<(String, RuntimeHead)> {
    let meta = heads::read_metadata_of(path)?;
    if meta.backbone != backbone {
        return Err(Error::HeadBackboneMismatch {
            path: path.display().to_string(), head_backbone: meta.backbone, checkpoint_backbone: backbone.to_string(),
        });
    }
    let head = runtime.load_head(path, &path.display().to_string())?;
    Ok((meta.label, head))
}

/// One string for the handshake: `name=label` pairs in catalog order.
fn head_label(labels: &HashMap<String, String>) -> String {
    head_names()
        .iter()
        .filter_map(|name| labels.get(*name).map(|label| format!("{name}={label}")))
        .collect::<Vec<_>>()
        .join(",")
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::{scratch_dir, write_tiny_checkpoint, write_tiny_head};

    fn tiny_engine() -> (Engine, crate::testutil::ScratchDir) {
        let dir = scratch_dir("engine");
        write_tiny_checkpoint(&dir);
        let opts = EngineOptions {
            model_dir: dir.to_path_buf(),
            model_id: "tiny/model".into(),
            device: DeviceChoice::Cpu,
            max_rows: 2,
            ..Default::default()
        };
        (Engine::load(&opts).unwrap(), dir)
    }

    #[test]
    fn every_named_head_is_a_catalog_head_once() {
        let names = head_names();
        for head in [HEAD_TURN_LOAD, HEAD_UNIT_RANK, HEAD_CODE_RANK, HEAD_WEB_RANK, HEAD_RETENTION] {
            assert_eq!(names.iter().filter(|name| **name == head).count(), 1, "{head}");
        }
        assert_eq!(names.len(), 5, "catalog heads without an engine name: {names:?}");
    }

    #[test]
    fn the_engine_answers_every_primitive_and_ranks_in_chunks() {
        let (engine, _dir) = tiny_engine();
        assert_eq!(engine.identity().head, "");
        assert_eq!(engine.identity().model, "tiny/model");
        assert_eq!(engine.identity().dtype, "f32");
        assert_eq!(engine.identity().device, "cpu");
        assert!(engine.identity().adapter.is_empty());

        let questions: IndexMap<String, Question> = [
            (
                "pick".to_string(),
                Question::choice("pick one").bare_option("a").bare_option("b").into(),
            ),
            (
                "level".to_string(),
                Question::score("pick one").level("a").level("b").level("c").into(),
            ),
            ("yes".to_string(), Question::noul("the statement holds").into()),
        ]
        .into_iter()
        .collect();
        let out = engine
            .decide(HEAD_TURN_LOAD, &Value::String("hello world".into()), &questions)
            .unwrap();
        assert_eq!(out.keys().collect::<Vec<_>>(), ["pick", "level", "yes"]);
        let multi: IndexMap<String, Question> = [(
            "tools".to_string(),
            Question::multi("which?").bare_option("a").bare_option("b").bare_option("c").into(),
        )]
        .into_iter()
        .collect();
        let multi_out =
            engine.decide(HEAD_TURN_LOAD, &Value::String("hello world".into()), &multi).unwrap();
        let tools = &multi_out["tools"];
        assert_eq!(tools.kind, QType::Multi);
        let probs = tools.probabilities.as_ref().unwrap();
        assert_eq!(probs.len(), 3);
        assert!(probs.values().all(|p| (0.0..=1.0).contains(p)));
        assert!(tools.choice.is_none());
        assert!((0.5..=1.0).contains(&tools.confidence));
        let pick = &out["pick"];
        assert!(["a", "b"].contains(&pick.choice.as_deref().unwrap()));
        assert_eq!(pick.probabilities.as_ref().unwrap().len(), 2);
        let level = &out["level"];
        assert!((0.0..=2.0).contains(&level.score.unwrap()));
        assert_eq!(level.distribution.as_ref().unwrap().len(), 3);
        let yes = &out["yes"];
        assert!((0.0..=1.0).contains(&yes.noul.unwrap()));
        assert!(yes.confidence >= 0.5);

        // Multi options must decode via independent per-option sigmoid, not softmax.
        let multi_item = Item {
            qtype: QType::Multi,
            labels: vec!["a".into(), "b".into()],
            ids: vec![],
            markers: vec![0, 1],
        };
        let multi_unit = engine.decode(QType::Multi, &multi_item, &[0.0, 3.0_f32.ln()]);
        let unit_probs = multi_unit.probabilities.as_ref().unwrap();
        assert!((unit_probs["a"] - 0.5).abs() < 1e-4, "a = {}", unit_probs["a"]);
        assert!((unit_probs["b"] - 0.75).abs() < 1e-4, "b = {}", unit_probs["b"]);
        assert!((multi_unit.confidence - 0.625).abs() < 1e-4, "conf = {}", multi_unit.confidence);

        // Five discriminating vocab candidates over max_rows=2 forward in three chunks
        // and must match singleton scores at each exact position.
        let candidates: Vec<String> = vec![
            "pick".into(),
            "one".into(),
            "level".into(),
            "choice question".into(),
            "score noul".into(),
        ];
        let scores = engine.rank(HEAD_CODE_RANK, "pick one", &candidates).unwrap();
        assert_eq!(scores.len(), 5);
        assert!(scores.iter().all(|s| (0.0..=4.0).contains(s)));
        let singletons: Vec<f32> = candidates
            .iter()
            .map(|c| engine.rank(HEAD_CODE_RANK, "pick one", std::slice::from_ref(c)).unwrap()[0])
            .collect();
        for (i, (&got, &want)) in scores.iter().zip(&singletons).enumerate() {
            assert!(
                (got - want).abs() < 1e-3,
                "rank position {i} ({:?}): chunked={got} singleton={want} (all={scores:?} vs {singletons:?})",
                candidates[i]
            );
        }
        assert!(
            singletons.iter().any(|&s| (s - singletons[0]).abs() > 1e-4),
            "candidates must produce distinct scores to detect reordering: {singletons:?}"
        );
        assert!(engine.decide(HEAD_TURN_LOAD, &Value::Null, &IndexMap::new()).unwrap().is_empty());
        assert!(engine.rank(HEAD_CODE_RANK, "x", &[]).unwrap().is_empty());
        let err = engine.rank("bogus", "x", &candidates).unwrap_err();
        assert!(matches!(err, Error::Protocol(ref m) if m.contains("bogus")), "{err}");
    }

    #[test]
    fn the_probe_times_the_reference_batch() {
        let (mut engine, _dir) = tiny_engine();
        engine.probe().unwrap();
        engine.record_probe(Duration::from_micros(12_345));
        assert_eq!(engine.identity().probe_ms, Some(12.3));
        assert_eq!(reference_candidates(REFERENCE_CANDIDATES).len(), REFERENCE_CANDIDATES);
    }

    #[test]
    fn a_head_file_serves_its_method_and_the_base_head_serves_the_rest() {
        let dir = scratch_dir("engine-heads");
        write_tiny_checkpoint(&dir);
        let rank = write_tiny_head(&dir, "rank-head", "tiny");
        let opts = EngineOptions {
            model_dir: dir.to_path_buf(),
            device: DeviceChoice::Cpu,
            heads: vec![(HEAD_CODE_RANK.to_string(), rank)],
            ..Default::default()
        };
        let engine = Engine::load(&opts).unwrap();
        assert_eq!(engine.identity().head, "code-rank=rank-head");
        assert!(engine.validate_tool_encoding(HEAD_CODE_RANK, false).is_ok());
        assert!(engine.validate_tool_encoding(HEAD_CODE_RANK, true).is_err());
        assert_eq!(engine.identity().model, "tiny");
        assert_eq!(engine.head_labels().get(HEAD_CODE_RANK).map(String::as_str), Some("rank-head"));
        assert!(engine.head_labels().get(HEAD_TURN_LOAD).is_none());
        let candidates = ["hello world".to_string()];
        // The loaded head answers; a head that did not load is refused rather than
        // answered by the checkpoint's own untrained head.
        assert_eq!(engine.rank(HEAD_CODE_RANK, "pick", &candidates).unwrap().len(), 1);
        let refused = engine.rank(HEAD_WEB_RANK, "pick", &candidates).unwrap_err();
        assert!(matches!(refused, Error::HeadNotLoaded { ref name, .. } if name == HEAD_WEB_RANK), "{refused}");
        // Warming never depends on which heads loaded.
        engine.warm().unwrap();
    }

    #[test]
    fn a_head_from_another_backbone_is_refused() {
        let dir = scratch_dir("engine-wrong-head");
        write_tiny_checkpoint(&dir);
        let other = write_tiny_head(&dir, "other", "answerdotai/ModernBERT-large");
        let opts = EngineOptions {
            model_dir: dir.to_path_buf(),
            device: DeviceChoice::Cpu,
            heads: vec![(HEAD_TURN_LOAD.to_string(), other)],
            ..Default::default()
        };
        let err = match Engine::load(&opts) {
            Ok(_) => panic!("a head from another backbone loaded"),
            Err(e) => e,
        };
        assert!(matches!(err, Error::HeadBackboneMismatch { ref head_backbone, ref checkpoint_backbone, .. } if head_backbone == "answerdotai/ModernBERT-large" && checkpoint_backbone == "tiny"), "{err}");
    }

    #[test]
    fn the_handshake_label_lists_loaded_heads_in_catalog_order() {
        let two: HashMap<String, String> = [(HEAD_CODE_RANK, "cr-r3"), (HEAD_TURN_LOAD, "tl-r1")]
            .into_iter()
            .map(|(a, b)| (a.into(), b.into()))
            .collect();
        assert_eq!(head_label(&two), "turn-load=tl-r1,code-rank=cr-r3");
        assert_eq!(head_label(&HashMap::new()), "");
        let unknown = EngineOptions {
            heads: vec![("bogus".to_string(), PathBuf::from("/x"))],
            ..Default::default()
        };
        let err = Engine::load(&unknown).unwrap_err();
        assert!(matches!(err, Error::Head(ref m) if m.contains("bogus")), "{err}");
    }
}
