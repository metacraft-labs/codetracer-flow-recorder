//! Where each helper NDJSON record lands in the recorded trace: the steps it
//! opens, the values it stages and the tagged events it writes.
//!
//! The record kinds and their tags are documented on `TraceEvent` in
//! `src/tracer.rs`. These tests convert small streams with
//! `CadenceTracer::trace_low_level_events_from_events` and pin the resulting
//! events.

#[path = "common/low_level.rs"]
mod low_level;

use std::path::{Path, PathBuf};

use codetracer_trace_types::{EventLogKind, TraceLowLevelEvent};
use low_level::{
    convert, convert_at, functions, returns, special_events, steps, timeline, values, ENTRY,
};

fn entry() -> PathBuf {
    PathBuf::from(ENTRY)
}

/// The `(kind, metadata, content)` of every special event the stream writes.
fn events_of(ndjson: &str) -> Vec<(EventLogKind, String, String)> {
    special_events(&convert(ndjson))
}

fn tag(kind: EventLogKind, text: &str) -> (EventLogKind, String, String) {
    (kind, text.to_string(), text.to_string())
}

// ---------------------------------------------------------------------------
// Calls
// ---------------------------------------------------------------------------

#[test]
fn a_call_with_a_known_access_modifier_writes_its_visibility_tag() {
    for (access, tag_name) in [
        ("self", "AccessSelf"),
        ("contract", "AccessContract"),
        ("account", "AccessAccount"),
        ("all", "AccessAll"),
    ] {
        let ndjson = format!(r#"{{"type":"call","name":"C.f","access":"{access}"}}"#);
        assert_eq!(
            events_of(&ndjson),
            vec![tag(
                EventLogKind::TraceLogEvent,
                &format!("CadenceAccess:C.f:{tag_name}")
            )],
            "access({access})"
        );
    }
}

#[test]
fn a_call_with_an_unknown_or_absent_access_modifier_writes_no_tag() {
    assert_eq!(
        events_of(r#"{"type":"call","name":"f","access":"priv"}"#),
        vec![]
    );
    assert_eq!(events_of(r#"{"type":"call","name":"f"}"#), vec![]);
}

#[test]
fn a_script_entry_call_writes_its_entry_tag() {
    assert_eq!(
        events_of(r#"{"type":"call","name":"main","script":true}"#),
        vec![tag(EventLogKind::TraceLogEvent, "CadenceScriptEntry:main")]
    );
    assert_eq!(
        events_of(r#"{"type":"call","name":"main","script":false}"#),
        vec![]
    );
}

#[test]
fn call_arguments_ride_on_the_call_and_are_locals_of_the_open_step() {
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":1}
{"type":"call","name":"add","args":[{"name":"x","value":"10","cadence_type":"Int"},{"name":"flag","value":"true","cadence_type":"Bool"}]}
{"type":"step","file":"entry.cdc","line":2}"#,
    );
    let args: Vec<Vec<String>> = events
        .iter()
        .filter_map(|e| match e {
            TraceLowLevelEvent::Call(call) => Some(
                call.args
                    .iter()
                    .map(|a| low_level::shape(&a.value))
                    .collect(),
            ),
            _ => None,
        })
        .collect();
    // The first call is the writer's own `<toplevel>`.
    assert_eq!(
        args,
        vec![
            vec![],
            vec!["Int(10)".to_string(), "Bool(true)".to_string()]
        ]
    );
    assert_eq!(
        timeline(&events),
        vec![
            "call 0",
            "step 1",
            "value x=Int(10)",
            "value flag=Bool(true)",
            "call 2",
            "step 2",
        ]
    );
}

// ---------------------------------------------------------------------------
// Returns and deferred bindings
// ---------------------------------------------------------------------------

#[test]
fn a_void_return_records_no_value() {
    for value in [r#""value":"""#, r#""value":"nil""#, r#""value":"Void""#, ""] {
        let sep = if value.is_empty() { "" } else { "," };
        let ndjson = format!(r#"{{"type":"return"{sep}{value}}}"#);
        assert_eq!(returns(&convert(&ndjson)), vec!["None"], "{ndjson}");
    }
}

#[test]
fn a_return_value_is_typed() {
    let events = convert(
        r#"{"type":"return","value":"42","cadence_type":"Int"}
{"type":"return","value":"true","cadence_type":"Bool"}
{"type":"return","value":"\"ok\"","cadence_type":"String"}
{"type":"return","value":"[1]","cadence_type":"[Int]"}"#,
    );
    assert_eq!(
        returns(&events),
        vec![
            "Int(42)",
            "Bool(true)",
            r#"String("\"ok\"")"#,
            "Seq[Int(1)]"
        ]
    );
}

#[test]
fn a_binding_reported_after_a_return_belongs_to_the_next_step() {
    // `let x = C.foo()`: the helper reports `x` after foo's return.
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":1}
{"type":"call","name":"C.foo"}
{"type":"step","file":"entry.cdc","line":10}
{"type":"return","value":"5","cadence_type":"Int"}
{"type":"variable","name":"x","value":"5","cadence_type":"Int"}
{"type":"step","file":"entry.cdc","line":2}
{"type":"variable","name":"y","value":"6","cadence_type":"Int"}"#,
    );
    assert_eq!(
        timeline(&events),
        vec![
            "call 0",
            "step 1",
            "call 0",
            "step 10",
            "return Int(5)",
            "step 2",
            "value x=Int(5)",
            "value y=Int(6)",
        ]
    );
}

#[test]
fn a_binding_with_no_step_after_it_is_still_recorded() {
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":1}
{"type":"return","value":"5","cadence_type":"Int"}
{"type":"variable","name":"x","value":"5","cadence_type":"Int"}"#,
    );
    assert_eq!(
        values(&events),
        vec![("x".to_string(), "Int(5)".to_string())]
    );
}

// ---------------------------------------------------------------------------
// Steps and their source files
// ---------------------------------------------------------------------------

#[test]
fn a_step_resolves_its_file_against_the_entry_source() {
    let events = convert(
        r#"{"type":"step","file":"","line":1}
{"type":"step","file":"entry.cdc","line":2}
{"type":"step","file":" entry.cdc ","line":3}
{"type":"step","file":"Lib.cdc","line":4}
{"type":"step","file":"contracts/Other.cdc","line":5}"#,
    );
    assert_eq!(
        steps(&events),
        vec![
            (entry(), 1),
            (entry(), 2),
            (entry(), 3),
            (PathBuf::from("/fixtures/flow/Lib.cdc"), 4),
            (PathBuf::from("contracts/Other.cdc"), 5),
        ]
    );
}

#[test]
fn a_bare_file_name_beside_a_relative_entry_stays_bare() {
    let events = convert_at(
        Path::new("entry.cdc"),
        r#"{"type":"step","file":"Lib.cdc","line":4}"#,
    );
    assert_eq!(steps(&events), vec![(PathBuf::from("Lib.cdc"), 4)]);
}

// ---------------------------------------------------------------------------
// Resource lifecycle
// ---------------------------------------------------------------------------

#[test]
fn a_resource_create_records_the_resource_and_its_owner() {
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":5}
{"type":"resource_create","resource_type":"FlowToken.Vault","uuid":1001,"owner":"0x01","file":"entry.cdc","line":5}"#,
    );
    assert_eq!(
        values(&events),
        vec![(
            "@resource:FlowToken.Vault#1001".to_string(),
            r#"String("created(owner=0x01)")"#.to_string()
        )]
    );
    assert_eq!(
        special_events(&events),
        vec![(
            EventLogKind::TraceLogEvent,
            "CadenceResourceCreate:FlowToken.Vault#1001".to_string(),
            "owner=0x01".to_string()
        )]
    );
    assert!(
        functions(&events).contains(&"FlowToken.Vault.init".to_string()),
        "the resource's initializer is a known function: {:?}",
        functions(&events)
    );
}

#[test]
fn a_resource_move_records_both_owners() {
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":10}
{"type":"resource_move","resource_type":"FlowToken.Vault","uuid":1001,"from_owner":"0x01","to_owner":"0x02","file":"entry.cdc","line":10}"#,
    );
    assert_eq!(
        values(&events),
        vec![(
            "@resource:FlowToken.Vault#1001".to_string(),
            r#"String("moved(0x01 -> 0x02)")"#.to_string()
        )]
    );
    assert_eq!(
        special_events(&events),
        vec![(
            EventLogKind::TraceLogEvent,
            "CadenceResourceMove:FlowToken.Vault#1001".to_string(),
            "from=0x01 to=0x02".to_string()
        )]
    );
}

#[test]
fn a_resource_destroy_records_the_last_owner() {
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":15}
{"type":"resource_destroy","resource_type":"FlowToken.Vault","uuid":1001,"owner":"0x02","file":"entry.cdc","line":15}"#,
    );
    assert_eq!(
        values(&events),
        vec![(
            "@resource:FlowToken.Vault#1001".to_string(),
            r#"String("destroyed(owner=0x02)")"#.to_string()
        )]
    );
    assert_eq!(
        special_events(&events),
        vec![(
            EventLogKind::TraceLogEvent,
            "CadenceResourceDestroy:FlowToken.Vault#1001".to_string(),
            "owner=0x02".to_string()
        )]
    );
}

#[test]
fn a_resource_record_at_the_open_statement_opens_no_second_step() {
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":5}
{"type":"resource_create","resource_type":"R","uuid":1,"owner":"0x01","file":"entry.cdc","line":5}
{"type":"resource_move","resource_type":"R","uuid":1,"from_owner":"0x01","to_owner":"0x02","file":"entry.cdc","line":5}"#,
    );
    assert_eq!(steps(&events), vec![(entry(), 5)]);
}

#[test]
fn a_resource_record_elsewhere_opens_its_own_step_in_its_own_file() {
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":5}
{"type":"resource_create","resource_type":"R","uuid":1,"owner":"0x01","file":"entry.cdc","line":6}
{"type":"resource_move","resource_type":"R","uuid":1,"from_owner":"0x01","to_owner":"0x02","file":"FlowToken.cdc","line":6}
{"type":"resource_destroy","resource_type":"R","uuid":1,"owner":"0x02","file":"FlowToken.cdc","line":6}"#,
    );
    assert_eq!(
        steps(&events),
        vec![
            (entry(), 5),
            (entry(), 6),
            (PathBuf::from("/fixtures/flow/FlowToken.cdc"), 6),
        ]
    );
}

#[test]
fn a_resource_record_after_a_call_opens_a_step_even_on_the_callers_line() {
    // The call flushed the caller's step, so nothing is open at line 5.
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":5}
{"type":"call","name":"f"}
{"type":"resource_create","resource_type":"R","uuid":1,"owner":"0x01","file":"entry.cdc","line":5}"#,
    );
    assert_eq!(steps(&events), vec![(entry(), 5), (entry(), 5)]);
    assert_eq!(
        timeline(&events),
        vec![
            "call 0",
            "step 5",
            "call 0",
            "step 5",
            "value @resource:R#1=String(\"created(owner=0x01)\")",
            "event CadenceResourceCreate:R#1",
        ]
    );
}

#[test]
fn an_owner_change_steps_at_its_line_and_writes_its_tag() {
    let events = convert(
        r#"{"type":"resource_owner_change","resource_type":"Vault","uuid":7,"from_owner":"0x01","to_owner":"0x02","file":"entry.cdc","line":9}"#,
    );
    assert_eq!(steps(&events), vec![(entry(), 9)]);
    assert_eq!(
        special_events(&events),
        vec![(
            EventLogKind::TraceLogEvent,
            "ResourceOwnerChange:Vault#7".to_string(),
            "ResourceOwnerChange:Vault#7: 0x01 -> 0x02".to_string()
        )]
    );
}

// ---------------------------------------------------------------------------
// Errors and events
// ---------------------------------------------------------------------------

#[test]
fn pre_and_post_condition_failures_are_tagged_apart_from_runtime_errors() {
    let msg = "boom";
    let cases = [
        (
            r#","error_kind":"pre""#,
            EventLogKind::TraceLogEvent,
            "CadencePreCondition",
        ),
        (
            r#","error_kind":"post""#,
            EventLogKind::TraceLogEvent,
            "CadencePostCondition",
        ),
        (
            r#","error_kind":"panic""#,
            EventLogKind::Error,
            "CadenceRuntimeError",
        ),
        (
            r#","error_kind":"other""#,
            EventLogKind::Error,
            "CadenceRuntimeError",
        ),
        ("", EventLogKind::Error, "CadenceRuntimeError"),
    ];
    for (kind_field, kind, metadata) in cases {
        let ndjson = format!(r#"{{"type":"error","message":"{msg}"{kind_field}}}"#);
        assert_eq!(
            events_of(&ndjson),
            vec![(kind, metadata.to_string(), msg.to_string())],
            "{ndjson}"
        );
    }
}

#[test]
fn a_force_nil_unwrap_writes_its_tag() {
    assert_eq!(
        events_of(r#"{"type":"force_nil_unwrap","context":"maybe!"}"#),
        vec![tag(EventLogKind::TraceLogEvent, "ForceNilUnwrap:maybe!")]
    );
}

#[test]
fn each_composite_kind_writes_its_own_tag_and_others_write_none() {
    let events = events_of(
        r#"{"type":"composite_kind","kind":"structure","type_name":"S"}
{"type":"composite_kind","kind":"resource","type_name":"R"}
{"type":"composite_kind","kind":"event","type_name":"E"}
{"type":"composite_kind","kind":"contract","type_name":"C"}"#,
    );
    assert_eq!(
        events,
        vec![
            tag(EventLogKind::TraceLogEvent, "CompositeKindStructure:S"),
            tag(EventLogKind::TraceLogEvent, "CompositeKindResource:R"),
            tag(EventLogKind::TraceLogEvent, "CompositeKindEvent:E"),
        ]
    );
}

#[test]
fn type_metadata_records_write_their_tags() {
    let events = events_of(
        r#"{"type":"any_type_bind","static_type":"AnyResource","runtime_type":"Vault","varname":"r"}
{"type":"type_alias","alias_name":"Balance","underlying_type":"UFix64"}
{"type":"attachment_attach","attachment_type":"Badge","target_type":"Vault"}
{"type":"attachment_remove","attachment_type":"Badge","target_type":"Vault"}"#,
    );
    assert_eq!(
        events,
        vec![
            tag(
                EventLogKind::TraceLogEvent,
                "CadenceAnyType:AnyResource:Vault:r"
            ),
            tag(
                EventLogKind::TraceLogEvent,
                "CadenceTypeAlias:Balance:UFix64"
            ),
            tag(
                EventLogKind::TraceLogEvent,
                "CadenceAttachmentAttach:Badge:Vault"
            ),
            tag(
                EventLogKind::TraceLogEvent,
                "CadenceAttachmentRemove:Badge:Vault"
            ),
        ]
    );
}

#[test]
fn a_cadence_event_record_keeps_its_payload() {
    assert_eq!(
        events_of(r#"{"type":"event","name":"E","payload":"E(a: 1)"}"#),
        vec![(
            EventLogKind::EvmEvent,
            "CadenceEvent:E".to_string(),
            "E(a: 1)".to_string()
        )]
    );
}

#[test]
fn an_emit_lists_its_fields_in_order_and_stages_each_as_a_typed_local() {
    let events = convert(
        r#"{"type":"step","file":"entry.cdc","line":3}
{"type":"emit","name":"Transfer","fields":[{"name":"amount","value":"1.5","cadence_type":"UFix64"},{"name":"to","value":"0x02","cadence_type":"Address"},{"name":"memo","value":"\"hi\"","cadence_type":"String"}]}"#,
    );
    assert_eq!(
        special_events(&events),
        vec![(
            EventLogKind::EvmEvent,
            "CadenceEmit:Transfer".to_string(),
            r#"CadenceEmit:Transfer(amount: 1.5, to: 0x02, memo: "hi")"#.to_string()
        )]
    );
    assert_eq!(
        values(&events),
        vec![
            (
                "emit:Transfer.amount".to_string(),
                "Int(150000000)".to_string()
            ),
            ("emit:Transfer.to".to_string(), "Int(2)".to_string()),
            (
                "emit:Transfer.memo".to_string(),
                r#"String("\"hi\"")"#.to_string()
            ),
        ]
    );
}

#[test]
fn an_emit_with_one_field_or_none_has_no_separator() {
    assert_eq!(
        events_of(r#"{"type":"emit","name":"Ping"}"#),
        vec![(
            EventLogKind::EvmEvent,
            "CadenceEmit:Ping".to_string(),
            "CadenceEmit:Ping()".to_string()
        )]
    );
    assert_eq!(
        events_of(
            r#"{"type":"emit","name":"One","fields":[{"name":"a","value":"1","cadence_type":"Int"}]}"#
        ),
        vec![(
            EventLogKind::EvmEvent,
            "CadenceEmit:One".to_string(),
            "CadenceEmit:One(a: 1)".to_string()
        )]
    );
}
