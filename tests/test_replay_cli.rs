//! `codetracer-flow-recorder replay` against a stand-in replay helper.
//!
//! The recorder drives `cadence-replay-helper` (named by
//! `CADENCE_REPLAY_HELPER_BIN`) and converts the NDJSON it prints. A shell
//! script stands in for the helper here: it records its arguments, writes a
//! transaction script and a verdict where it is told to, and prints a short
//! statement stream, so these tests need neither the Go helper nor a network.

use std::path::{Path, PathBuf};
use std::process::{Command, Output};

use codetracer_flow_recorder::replay::derived_recording_id;

// ---------------------------------------------------------------------------
// The recording id derivation
// ---------------------------------------------------------------------------

fn tx(hex: &str) -> [u8; 32] {
    let mut out = [0u8; 32];
    for (i, byte) in out.iter_mut().enumerate() {
        *byte = u8::from_str_radix(&hex[2 * i..2 * i + 2], 16).unwrap();
    }
    out
}

#[test]
fn a_derived_id_lays_out_time_version_and_transaction_bits() {
    // 48 bits of time, version 7 and 4 bits of tx[0], tx[1], variant 0b10 and
    // 6 bits of tx[2], then tx[3..10].
    let counting: [u8; 32] = std::array::from_fn(|i| i as u8);
    assert_eq!(
        derived_recording_id(0x0123_4567_89ab, &counting),
        "01234567-89ab-7001-8203-040506070809"
    );
    let mainnet = tx("c8f9190752baabcbe010c201d4b34bcda9c3de91b53a6fe6accf8d95442e0611");
    assert_eq!(
        derived_recording_id(1_760_964_548_123, &mainnet),
        "019a01aa-961b-78f9-9907-52baabcbe010"
    );
}

#[test]
fn a_derived_id_keeps_only_48_bits_of_the_timestamp() {
    let counting: [u8; 32] = std::array::from_fn(|i| i as u8);
    assert_eq!(
        derived_recording_id(0xffff_0123_4567_89ab, &counting),
        derived_recording_id(0x0123_4567_89ab, &counting)
    );
}

// ---------------------------------------------------------------------------
// The stand-in helper
// ---------------------------------------------------------------------------

/// The verdict the stand-in writes: the mainnet fixture's own block time and
/// transaction id unless a test overrides them.
const FIXTURE_TX: &str = "c8f9190752baabcbe010c201d4b34bcda9c3de91b53a6fe6accf8d95442e0611";
const FIXTURE_MS: u64 = 1_792_496_703_484;

struct Helper {
    dir: tempfile::TempDir,
}

impl Helper {
    /// A stand-in that writes `verdict` (JSON) to `--verdict-out`, a
    /// transaction script into `--source-dir`, and exits with `status` after
    /// printing a call, two steps and a return (or, on failure, a message on
    /// stderr).
    fn new(verdict: &str, status: i32) -> Self {
        Self::with_stream(
            verdict,
            status,
            "printf 'transaction { execute { let x = 1 } }\\n' > \"$src/t.abcd.cdc\"\n\
             echo '{\"type\":\"call\",\"name\":\"execute\"}'\n\
             echo '{\"type\":\"step\",\"file\":\"t.abcd.cdc\",\"line\":1,\"column\":15}'\n\
             echo '{\"type\":\"variable\",\"name\":\"x\",\"value\":\"1\",\"cadence_type\":\"Int\"}'\n\
             echo '{\"type\":\"return\"}'\n",
        )
    }

    /// The same stand-in, but on success it runs `stream` (shell, with the
    /// source directory in `$src`) to write sources and print the NDJSON.
    fn with_stream(verdict: &str, status: i32, stream: &str) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let args = dir.path().join("args.txt");
        let verdict_file = dir.path().join("verdict.json");
        std::fs::write(&verdict_file, verdict).unwrap();
        let script = format!(
            "#!/bin/sh\n\
             printf '%s\\n' \"$@\" > '{args}'\n\
             src=''; out=''; prev=''\n\
             for a in \"$@\"; do\n\
               [ \"$prev\" = '--source-dir' ] && src=\"$a\"\n\
               [ \"$prev\" = '--verdict-out' ] && out=\"$a\"\n\
               prev=\"$a\"\n\
             done\n\
             if [ {status} -ne 0 ]; then echo 'access node refused the block' >&2; exit {status}; fi\n\
             cp '{verdict}' \"$out\"\n\
             {stream}",
            args = args.display(),
            verdict = verdict_file.display(),
        );
        let bin = dir.path().join("cadence-replay-helper");
        std::fs::write(&bin, script).unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&bin, std::fs::Permissions::from_mode(0o755)).unwrap();
        }
        Helper { dir }
    }

    fn fixture() -> Self {
        Self::new(&verdict(FIXTURE_MS, FIXTURE_TX), 0)
    }

    fn bin(&self) -> PathBuf {
        self.dir.path().join("cadence-replay-helper")
    }

    /// The arguments of the stand-in's last run.
    fn args(&self) -> Vec<String> {
        std::fs::read_to_string(self.dir.path().join("args.txt"))
            .unwrap()
            .lines()
            .map(str::to_string)
            .collect()
    }

    /// Run `replay --tx-hash 0xABCD -o <out>` plus `extra`.
    fn replay(&self, out: &Path, extra: &[&str]) -> Output {
        Command::new(env!("CARGO_BIN_EXE_codetracer-flow-recorder"))
            .args([
                "replay",
                "--tx-hash",
                "0xABCD",
                "--access-node",
                "an.example:9000",
            ])
            .arg("-o")
            .arg(out)
            .args(extra)
            .env("CADENCE_REPLAY_HELPER_BIN", self.bin())
            .env_remove("CODETRACER_FLOW_RECORDER_DISABLED")
            .output()
            .expect("run the recorder")
    }
}

fn verdict(ms: u64, tx: &str) -> String {
    format!(r#"{{"blockTimestampMs": {ms}, "transactionId": "{tx}", "reproduced": true}}"#)
}

fn ct_bytes(out: &Path) -> Vec<u8> {
    let ct = std::fs::read_dir(out)
        .unwrap()
        .filter_map(|e| e.ok())
        .map(|e| e.path())
        .find(|p| p.extension().is_some_and(|x| x == "ct"))
        .unwrap_or_else(|| panic!("no .ct container in {}", out.display()));
    std::fs::read(ct).unwrap()
}

fn assert_ok(output: &Output) {
    assert!(
        output.status.success(),
        "replay failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );
}

// ---------------------------------------------------------------------------
// The replay subcommand
// ---------------------------------------------------------------------------

#[cfg(unix)]
#[test]
fn replay_writes_a_container_and_hands_the_helper_its_transcript_options() {
    let helper = Helper::fixture();
    let tmp = tempfile::tempdir().unwrap();
    let out = tmp.path().join("out");
    let inputs = tmp.path().join("in");
    let record = tmp.path().join("rec");
    let output = helper.replay(
        &out,
        &[
            "--inputs",
            inputs.to_str().unwrap(),
            "--record-inputs",
            record.to_str().unwrap(),
        ],
    );
    assert_ok(&output);
    assert!(!ct_bytes(&out).is_empty());
    let args = helper.args();
    let after = |flag: &str| {
        let i = args.iter().position(|a| a == flag).unwrap_or_else(|| {
            panic!("{flag} not passed to the helper: {args:?}");
        });
        args[i + 1].clone()
    };
    assert_eq!(after("--tx-id"), "abcd");
    assert_eq!(after("--access-node"), "an.example:9000");
    assert_eq!(after("--from-inputs"), inputs.display().to_string());
    assert_eq!(after("--record-inputs"), record.display().to_string());
    assert_eq!(
        after("--source-dir"),
        out.join("sources").display().to_string()
    );
}

#[cfg(unix)]
#[test]
fn replay_fails_with_the_helpers_message_when_the_helper_fails() {
    let helper = Helper::new(&verdict(FIXTURE_MS, FIXTURE_TX), 3);
    let tmp = tempfile::tempdir().unwrap();
    let output = helper.replay(&tmp.path().join("out"), &[]);
    assert!(!output.status.success(), "a failed helper fails the replay");
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        stderr.contains("access node refused the block"),
        "the helper's stderr is reported: {stderr}"
    );
}

/// A step that names no file is not a candidate for the entry source: with
/// no step in the transaction script, the entry is the first step that names
/// a file.
#[cfg(unix)]
#[test]
fn a_step_without_a_file_is_not_taken_as_the_entry_source() {
    let helper = Helper::with_stream(
        &verdict(FIXTURE_MS, FIXTURE_TX),
        0,
        "printf 'access(all) fun f() {\\n  let y = 2\\n}\\n' > \"$src/Lib.cdc\"\n\
         echo '{\"type\":\"step\",\"file\":\"\",\"line\":1}'\n\
         echo '{\"type\":\"step\",\"file\":\"Lib.cdc\",\"line\":2}'\n\
         echo '{\"type\":\"variable\",\"name\":\"y\",\"value\":\"2\",\"cadence_type\":\"Int\"}'\n",
    );
    let tmp = tempfile::tempdir().unwrap();
    let out = tmp.path().join("out");
    let output = helper.replay(&out, &[]);
    assert_ok(&output);
    assert!(!ct_bytes(&out).is_empty());
}

/// `--recording-id derive` takes the id from the verdict's block time and
/// transaction id: the container is byte for byte the one written with that
/// id pinned, and another block time gives another container.
#[cfg(unix)]
#[test]
fn a_derived_recording_id_is_the_one_computed_from_the_verdict() {
    let tmp = tempfile::tempdir().unwrap();
    let sources = tmp.path().join("sources");
    let src = sources.to_str().unwrap();
    let helper = Helper::fixture();

    let derived = tmp.path().join("derived");
    assert_ok(&helper.replay(&derived, &["--source-dir", src, "--recording-id", "derive"]));
    let expected = derived_recording_id(FIXTURE_MS, &tx(FIXTURE_TX));
    let pinned = tmp.path().join("pinned");
    assert_ok(&helper.replay(&pinned, &["--source-dir", src, "--recording-id", &expected]));
    assert_eq!(
        ct_bytes(&derived),
        ct_bytes(&pinned),
        "derive must use {expected}"
    );

    let minted = tmp.path().join("minted");
    assert_ok(&helper.replay(&minted, &["--source-dir", src]));
    assert_ne!(
        ct_bytes(&derived),
        ct_bytes(&minted),
        "control: a minted id writes another container"
    );

    let later = Helper::new(&verdict(FIXTURE_MS + 1, FIXTURE_TX), 0);
    let other = tmp.path().join("other");
    assert_ok(&later.replay(&other, &["--source-dir", src, "--recording-id", "derive"]));
    assert_ne!(ct_bytes(&derived), ct_bytes(&other), "another block time");
}

#[cfg(unix)]
#[test]
fn derive_refuses_a_verdict_without_a_block_time_or_a_transaction_id() {
    let cases = [
        (
            r#"{"blockTimestampMs": 0, "transactionId": "c8f9190752baabcbe010c201d4b34bcda9c3de91b53a6fe6accf8d95442e0611"}"#,
            "blockTimestampMs",
        ),
        (
            r#"{"transactionId": "c8f9190752baabcbe010c201d4b34bcda9c3de91b53a6fe6accf8d95442e0611"}"#,
            "blockTimestampMs",
        ),
        (r#"{"blockTimestampMs": 5}"#, "transactionId"),
        (
            r#"{"blockTimestampMs": 5, "transactionId": "c8f919"}"#,
            "not 32 bytes",
        ),
        (
            r#"{"blockTimestampMs": 5, "transactionId": "c8f9190752baabcbe010c201d4b34bcda9c3de91b53a6fe6accf8d95442e06zz"}"#,
            "transaction id",
        ),
    ];
    for (verdict, reason) in cases {
        let helper = Helper::new(verdict, 0);
        let tmp = tempfile::tempdir().unwrap();
        let output = helper.replay(&tmp.path().join("out"), &["--recording-id", "derive"]);
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert!(!output.status.success(), "{verdict} must be refused");
        assert!(stderr.contains(reason), "{verdict}: {stderr}");
    }
}
