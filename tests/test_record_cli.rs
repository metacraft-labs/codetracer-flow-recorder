//! `codetracer-flow-recorder record` against a stand-in trace helper.
//!
//! `record` runs `cadence-trace-helper` (named by `CADENCE_HELPER_BIN`) on the
//! program and converts the NDJSON it prints. A shell script stands in for the
//! helper, so these tests pin the recorder's side of that contract without
//! the Go toolchain.

#![cfg(unix)]

use std::path::{Path, PathBuf};
use std::process::{Command, Output};

use codetracer_trace_writer_nim::NimTraceReaderHandle;

/// Write an executable stand-in helper that prints `stdout`, writes `stderr`
/// and exits with `status`.
fn helper(dir: &Path, stdout: &str, stderr: &str, status: i32) -> PathBuf {
    use std::os::unix::fs::PermissionsExt;
    let out = dir.join("helper.out");
    std::fs::write(&out, stdout).unwrap();
    let bin = dir.join("cadence-trace-helper");
    std::fs::write(
        &bin,
        format!(
            "#!/bin/sh\ncat '{}'\necho '{stderr}' >&2\nexit {status}\n",
            out.display()
        ),
    )
    .unwrap();
    std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).unwrap();
    bin
}

fn record(helper: &Path, program: &Path, out: &Path) -> Output {
    Command::new(env!("CARGO_BIN_EXE_codetracer-flow-recorder"))
        .arg("record")
        .arg(program)
        .arg("-o")
        .arg(out)
        .env("CADENCE_HELPER_BIN", helper)
        .env_remove("CODETRACER_FLOW_RECORDER_DISABLED")
        .output()
        .expect("run the recorder")
}

fn container(out: &Path) -> NimTraceReaderHandle {
    let ct = std::fs::read_dir(out)
        .unwrap()
        .filter_map(|e| e.ok())
        .map(|e| e.path())
        .find(|p| p.extension().is_some_and(|x| x == "ct"))
        .unwrap_or_else(|| panic!("no .ct container in {}", out.display()));
    NimTraceReaderHandle::open(ct.to_str().unwrap()).unwrap()
}

#[test]
fn record_converts_the_statements_the_helper_reports() {
    let tmp = tempfile::tempdir().unwrap();
    let program = tmp.path().join("prog.cdc");
    std::fs::write(&program, "let a = 1\nlet b = 2\nlet c = 3\n").unwrap();
    let bin = helper(
        tmp.path(),
        r#"{"type":"call","name":"main"}
{"type":"step","file":"prog.cdc","line":1,"column":1}
{"type":"step","file":"prog.cdc","line":2,"column":1}
{"type":"step","file":"prog.cdc","line":3,"column":1}
{"type":"return"}
"#,
        "",
        0,
    );
    let out = tmp.path().join("out");
    let output = record(&bin, &program, &out);
    assert!(
        output.status.success(),
        "record failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    let reader = container(&out);
    let count = reader.step_count();
    let mut paths = vec![0; count as usize];
    let mut lines = vec![0; count as usize];
    let mut columns = vec![0; count as usize];
    reader
        .step_locations_with_columns(0, count, &mut paths, &mut lines, &mut columns)
        .unwrap();
    let in_program: Vec<u64> = paths
        .iter()
        .zip(&lines)
        .filter(|(id, _)| reader.path(**id).unwrap().ends_with("prog.cdc"))
        .map(|(_, line)| *line)
        .collect();
    assert!(
        in_program.ends_with(&[1, 2, 3]),
        "the helper's three statements are the trace's steps: {lines:?}"
    );
}

#[test]
fn record_fails_with_the_helpers_message_when_the_helper_fails() {
    let tmp = tempfile::tempdir().unwrap();
    let program = tmp.path().join("prog.cdc");
    std::fs::write(&program, "let a = 1\n").unwrap();
    let bin = helper(tmp.path(), "", "error: cannot find type Foo", 1);
    let output = record(&bin, &program, &tmp.path().join("out"));
    assert!(
        !output.status.success(),
        "a failed helper fails the recording"
    );
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        stderr.contains("cannot find type Foo"),
        "the helper's stderr is reported: {stderr}"
    );
}
