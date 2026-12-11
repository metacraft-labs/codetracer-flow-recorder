//! Readers over the in-memory event stream that
//! `CadenceTracer::trace_low_level_events_from_events` returns, for the test
//! crates that assert on exact payloads without a container decoder.
//!
//! Type ids are writer-assigned, so values are compared through [`shape`],
//! which renders a `ValueRecord` without them.

#![allow(dead_code)]

use std::path::{Path, PathBuf};

use codetracer_flow_recorder::tracer::{parse_ndjson, CadenceTracer};
use codetracer_trace_types::{EventLogKind, TraceLowLevelEvent, ValueRecord};

/// The entry source every helper below records against.
pub const ENTRY: &str = "/fixtures/flow/entry.cdc";

/// Convert an NDJSON stream with [`ENTRY`] as the entry source.
pub fn convert(ndjson: &str) -> Vec<TraceLowLevelEvent> {
    convert_at(Path::new(ENTRY), ndjson)
}

/// Convert an NDJSON stream with `entry` as the entry source.
pub fn convert_at(entry: &Path, ndjson: &str) -> Vec<TraceLowLevelEvent> {
    let events = parse_ndjson(ndjson).expect("NDJSON parses");
    CadenceTracer::trace_low_level_events_from_events(entry, &events).expect("conversion succeeds")
}

/// Every variable value in stream order, as `(name, shape)`.
pub fn values(events: &[TraceLowLevelEvent]) -> Vec<(String, String)> {
    let mut names: Vec<String> = Vec::new();
    let mut out = Vec::new();
    for event in events {
        match event {
            TraceLowLevelEvent::VariableName(name) => names.push(name.clone()),
            TraceLowLevelEvent::Value(full) => {
                out.push((names[full.variable_id.0].clone(), shape(&full.value)))
            }
            _ => {}
        }
    }
    out
}

/// The shape of the one value recorded for a variable called `v` whose
/// NDJSON `value` and `cadence_type` are given (`None` omits the type).
pub fn value_of(value: &str, cadence_type: Option<&str>) -> String {
    let variable = match cadence_type {
        Some(t) => {
            serde_json::json!({"type": "variable", "name": "v", "value": value, "cadence_type": t})
        }
        None => serde_json::json!({"type": "variable", "name": "v", "value": value}),
    };
    let ndjson = format!(
        "{{\"type\":\"step\",\"file\":\"entry.cdc\",\"line\":1}}\n{}",
        variable
    );
    let recorded: Vec<String> = values(&convert(&ndjson))
        .into_iter()
        .filter(|(name, _)| name == "v")
        .map(|(_, shape)| shape)
        .collect();
    assert_eq!(recorded.len(), 1, "one value for `v`, got {recorded:?}");
    recorded.into_iter().next().unwrap()
}

/// Every return value in stream order, as shapes.
pub fn returns(events: &[TraceLowLevelEvent]) -> Vec<String> {
    events
        .iter()
        .filter_map(|event| match event {
            TraceLowLevelEvent::Return(ret) => Some(shape(&ret.return_value)),
            _ => None,
        })
        .collect()
}

/// Every special event in stream order, as `(kind, metadata, content)`.
pub fn special_events(events: &[TraceLowLevelEvent]) -> Vec<(EventLogKind, String, String)> {
    events
        .iter()
        .filter_map(|event| match event {
            TraceLowLevelEvent::Event(e) => Some((e.kind, e.metadata.clone(), e.content.clone())),
            _ => None,
        })
        .collect()
}

/// Every step in stream order, as `(path, line)`.
///
/// The in-memory writer numbers paths in the order it first sees them, and
/// may announce one path twice (a registration, then its id), so the table is
/// the distinct paths in order of first appearance.
pub fn steps(events: &[TraceLowLevelEvent]) -> Vec<(PathBuf, i64)> {
    let mut paths: Vec<PathBuf> = Vec::new();
    let mut out = Vec::new();
    for event in events {
        match event {
            TraceLowLevelEvent::Path(path) if !paths.contains(path) => paths.push(path.clone()),
            TraceLowLevelEvent::Step(step) => {
                out.push((paths[step.path_id.0].clone(), step.line.0))
            }
            _ => {}
        }
    }
    out
}

/// Every registered function name in stream order.
pub fn functions(events: &[TraceLowLevelEvent]) -> Vec<String> {
    events
        .iter()
        .filter_map(|event| match event {
            TraceLowLevelEvent::Function(f) => Some(f.name.clone()),
            _ => None,
        })
        .collect()
}

/// A compact rendering of the stream: `step <line>`, `value <name>=<shape>`,
/// `call <arg count>`, `return <shape>` and `event <metadata>`, in order.
pub fn timeline(events: &[TraceLowLevelEvent]) -> Vec<String> {
    let mut names: Vec<String> = Vec::new();
    let mut out = Vec::new();
    for event in events {
        match event {
            TraceLowLevelEvent::VariableName(name) => names.push(name.clone()),
            TraceLowLevelEvent::Step(step) => out.push(format!("step {}", step.line.0)),
            TraceLowLevelEvent::Value(full) => out.push(format!(
                "value {}={}",
                names[full.variable_id.0],
                shape(&full.value)
            )),
            TraceLowLevelEvent::Call(call) => out.push(format!("call {}", call.args.len())),
            TraceLowLevelEvent::Return(ret) => {
                out.push(format!("return {}", shape(&ret.return_value)))
            }
            TraceLowLevelEvent::Event(e) => out.push(format!("event {}", e.metadata)),
            _ => {}
        }
    }
    out
}

/// Render a value without its type ids.
pub fn shape(value: &ValueRecord) -> String {
    fn list(values: &[ValueRecord]) -> String {
        values.iter().map(shape).collect::<Vec<_>>().join(", ")
    }
    match value {
        ValueRecord::Int { i, .. } => format!("Int({i})"),
        ValueRecord::Float { f, .. } => format!("Float({f})"),
        ValueRecord::Bool { b, .. } => format!("Bool({b})"),
        ValueRecord::String { text, .. } => format!("String({text:?})"),
        ValueRecord::Sequence { elements, .. } => format!("Seq[{}]", list(elements)),
        ValueRecord::Tuple { elements, .. } => format!("Tuple({})", list(elements)),
        ValueRecord::Struct { field_values, .. } => format!("Struct{{{}}}", list(field_values)),
        ValueRecord::Variant {
            discriminator,
            contents,
            ..
        } => format!("Variant({discriminator}, {})", shape(contents)),
        ValueRecord::Reference {
            dereferenced,
            mutable,
            ..
        } => format!("Ref(mutable={mutable}, {})", shape(dereferenced)),
        ValueRecord::Raw { r, .. } => format!("Raw({r:?})"),
        ValueRecord::Error { msg, .. } => format!("Error({msg:?})"),
        ValueRecord::None { .. } => "None".to_string(),
        ValueRecord::Cell { .. } => "Cell".to_string(),
        ValueRecord::BigInt { b, negative, .. } => {
            format!("BigInt({}{:?})", if *negative { "-" } else { "" }, b)
        }
        ValueRecord::Char { c, .. } => format!("Char({c:?})"),
    }
}

/// The `address` of a reference value recorded for `v`.
pub fn reference_address(value: &str, cadence_type: &str) -> u64 {
    let ndjson = format!(
        "{{\"type\":\"step\",\"file\":\"entry.cdc\",\"line\":1}}\n{}",
        serde_json::json!({"type": "variable", "name": "v", "value": value, "cadence_type": cadence_type})
    );
    convert(&ndjson)
        .iter()
        .find_map(|event| match event {
            TraceLowLevelEvent::Value(full) => match &full.value {
                ValueRecord::Reference { address, .. } => Some(*address),
                _ => None,
            },
            _ => None,
        })
        .expect("a reference value")
}
