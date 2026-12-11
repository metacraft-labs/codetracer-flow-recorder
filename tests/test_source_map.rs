//! `SourceMap`: byte offsets of a Cadence source to 1-based line numbers.

use std::path::Path;

use codetracer_flow_recorder::source_map::SourceMap;

fn map(source: &str) -> SourceMap {
    SourceMap::from_source(Path::new("program.cdc"), source)
}

#[test]
fn every_byte_of_a_line_maps_to_that_line() {
    let m = map("let a = 1\nlet b = 2\n");
    for offset in 0..=9 {
        assert_eq!(m.byte_to_line(offset), 1, "offset {offset}");
    }
    for offset in 10..=19 {
        assert_eq!(m.byte_to_line(offset), 2, "offset {offset}");
    }
    assert_eq!(
        m.byte_to_line(20),
        3,
        "the empty line after the last newline"
    );
}

#[test]
fn an_offset_past_the_end_maps_to_the_last_line() {
    let m = map("a\nb");
    assert_eq!(m.byte_to_line(2), 2);
    assert_eq!(m.byte_to_line(100), 2);
}

#[test]
fn lines_are_counted_by_newlines_plus_one() {
    assert_eq!(map("a\nb").line_count(), 2);
    assert_eq!(map("a\nb\n").line_count(), 3);
    assert_eq!(map("\n\n\n").line_count(), 4);
    assert_eq!(map("one line").line_count(), 1);
}

#[test]
fn offsets_are_bytes_not_characters() {
    // `é` is two bytes, so line 2 starts at byte 3.
    let m = map("é\nx");
    assert_eq!(m.byte_to_line(2), 1);
    assert_eq!(m.byte_to_line(3), 2);
}

#[test]
fn the_source_text_is_kept() {
    let text = "access(all) fun main() {}\n";
    assert_eq!(map(text).source_code(), text);
    assert_eq!(map("").source_code(), "");
}
