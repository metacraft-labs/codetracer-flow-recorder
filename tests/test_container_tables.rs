//! What the recorded CTFS container says about the sources and the values,
//! read back with the in-process `NimTraceReaderHandle`.
//!
//! The recorder registers every source it can read with its own per-line
//! byte-length table (`paths.dat` Layout A), so a reader can turn a step's
//! position back into a line and a column, and it records each value with
//! the Cadence type it was decoded as.

use std::path::{Path, PathBuf};

use codetracer_flow_recorder::tracer::{parse_ndjson, CadenceTracer};
use codetracer_trace_writer_nim::{NimTraceReaderHandle, PathTableKind};

/// Convert `ndjson` with `entry` as the entry source and open the container.
fn record(entry: &Path, ndjson: &str, out: &Path) -> NimTraceReaderHandle {
    let events = parse_ndjson(ndjson).expect("NDJSON parses");
    CadenceTracer::trace_program_from_events(entry, &events, out).expect("conversion succeeds");
    let ct = std::fs::read_dir(out)
        .unwrap()
        .filter_map(|e| e.ok())
        .map(|e| e.path())
        .find(|p| p.extension().is_some_and(|x| x == "ct"))
        .expect("a .ct container");
    NimTraceReaderHandle::open(ct.to_str().unwrap()).expect("the container opens")
}

fn path_id(reader: &NimTraceReaderHandle, name: &str) -> u64 {
    (0..reader.path_count())
        .find(|id| reader.path(*id).unwrap().ends_with(name))
        .unwrap_or_else(|| panic!("{name} is not in the path table"))
}

/// The per-line lengths the container holds for `name`.
fn line_table(reader: &NimTraceReaderHandle, name: &str) -> (Option<PathTableKind>, Vec<u32>) {
    let id = path_id(reader, name);
    let lines = (0..reader.line_count_raw(id))
        .map(|line| reader.line_length_raw(id, line as u32).unwrap())
        .collect();
    (reader.path_table_kind(id), lines)
}

fn write(dir: &Path, name: &str, text: &str) -> PathBuf {
    let path = dir.join(name);
    std::fs::write(&path, text).unwrap();
    path
}

#[test]
fn an_entry_source_on_disk_records_the_byte_length_of_each_line() {
    let tmp = tempfile::tempdir().unwrap();
    // The last line has no newline, and `é` is two bytes.
    let entry = write(tmp.path(), "lines.cdc", "ab\n\nxyz\né!");
    let reader = record(
        &entry,
        &format!(
            r#"{{"type":"step","file":"{}","line":4,"column":2}}"#,
            entry.display()
        ),
        &tmp.path().join("out"),
    );
    assert_eq!(
        line_table(&reader, "lines.cdc"),
        (Some(PathTableKind::Lines), vec![2, 0, 3, 3])
    );
}

#[test]
fn a_final_newline_does_not_add_a_line() {
    let tmp = tempfile::tempdir().unwrap();
    let entry = write(tmp.path(), "nl.cdc", "a\nbb\n");
    let reader = record(
        &entry,
        r#"{"type":"step","file":"nl.cdc","line":2,"column":1}"#,
        &tmp.path().join("out"),
    );
    assert_eq!(
        line_table(&reader, "nl.cdc"),
        (Some(PathTableKind::Lines), vec![1, 2])
    );
}

#[test]
fn an_imported_source_beside_the_entry_records_its_own_line_table() {
    let tmp = tempfile::tempdir().unwrap();
    let entry = write(tmp.path(), "main.cdc", "import Lib\nLib.go()\n");
    write(
        tmp.path(),
        "Lib.cdc",
        "access(all) contract Lib {\n  fun go() {}\n}\n",
    );
    let reader = record(
        &entry,
        r#"{"type":"step","file":"main.cdc","line":2,"column":1}
{"type":"call","name":"Lib.go"}
{"type":"step","file":"Lib.cdc","line":2,"column":3}
{"type":"return"}"#,
        &tmp.path().join("out"),
    );
    assert_eq!(
        line_table(&reader, "Lib.cdc"),
        (Some(PathTableKind::Lines), vec![26, 13, 1])
    );
    assert_eq!(
        line_table(&reader, "main.cdc"),
        (Some(PathTableKind::Lines), vec![10, 8])
    );
}

#[test]
fn each_value_is_recorded_with_its_cadence_type() {
    let tmp = tempfile::tempdir().unwrap();
    let entry = write(tmp.path(), "types.cdc", "let a = 1\n");
    let reader = record(
        &entry,
        r#"{"type":"step","file":"types.cdc","line":1,"column":1}
{"type":"variable","name":"n","value":"7","cadence_type":"Int"}
{"type":"variable","name":"amount","value":"1.5","cadence_type":"UFix64"}
{"type":"variable","name":"xs","value":"[1, 2]","cadence_type":"[Int]"}
{"type":"variable","name":"maybe","value":"nil","cadence_type":"Int?"}
{"type":"variable","name":"big","value":"1","cadence_type":"UInt256"}
{"type":"resource_create","resource_type":"Vault","uuid":9,"owner":"0x01","file":"types.cdc","line":1}
{"type":"step","file":"types.cdc","line":1,"column":9}"#,
        &tmp.path().join("out"),
    );
    let mut typed = Vec::new();
    for step in 0..reader.step_count() {
        for i in 0..reader.step_value_count(step) {
            let (varname, type_id, _) = reader.step_value(step, i).unwrap();
            typed.push((
                reader.varname(varname).unwrap(),
                reader.type_name(type_id).unwrap(),
            ));
        }
    }
    let typed_as = |name: &str| {
        typed
            .iter()
            .find(|(n, _)| n == name)
            .map(|(_, t)| t.clone())
            .unwrap_or_else(|| panic!("{name} not recorded: {typed:?}"))
    };
    assert_eq!(typed_as("n"), "Int");
    assert_eq!(typed_as("amount"), "UFix64");
    assert_eq!(typed_as("xs"), "[Int]");
    assert_eq!(typed_as("maybe"), "Int?");
    assert_eq!(typed_as("big"), "UInt256");
    assert_eq!(typed_as("@resource:Vault#9"), "@Resource:Vault");
}
