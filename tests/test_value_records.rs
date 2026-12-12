//! How the recorder types each Cadence value the helper prints.
//!
//! The helper reports a variable as its printed form plus an optional
//! `cadence_type`; the recorder decodes that into a typed `ValueRecord`
//! (see `value_record` in `src/tracer.rs`). Each test feeds one variable
//! through `CadenceTracer::trace_low_level_events_from_events` and pins the
//! decoded value's shape, type ids aside.

#[path = "common/low_level.rs"]
mod low_level;

use low_level::{reference_address, value_of};

// ---------------------------------------------------------------------------
// Arrays
// ---------------------------------------------------------------------------

#[test]
fn a_typed_array_decodes_each_element_with_the_element_type() {
    assert_eq!(
        value_of("[1, 2, 3]", Some("[Int]")),
        "Seq[Int(1), Int(2), Int(3)]"
    );
}

#[test]
fn a_single_element_array_keeps_its_element() {
    assert_eq!(value_of("[7]", Some("[Int]")), "Seq[Int(7)]");
}

#[test]
fn an_empty_array_has_no_elements() {
    assert_eq!(value_of("[]", Some("[Int]")), "Seq[]");
    assert_eq!(value_of("[]", None), "Seq[]");
}

#[test]
fn a_nested_array_is_split_only_at_its_own_commas() {
    assert_eq!(
        value_of("[[1, 2], [3]]", Some("[[Int]]")),
        "Seq[Seq[Int(1), Int(2)], Seq[Int(3)]]"
    );
}

#[test]
fn an_array_element_split_ignores_commas_and_brackets_inside_strings() {
    assert_eq!(
        value_of(r#"["a, b", "c]", "d"]"#, Some("[String]")),
        r#"Seq[String("\"a, b\""), String("\"c]\""), String("\"d\"")]"#
    );
}

#[test]
fn an_untyped_array_is_still_a_sequence() {
    assert_eq!(
        value_of("[1, [2, 3]]", None),
        "Seq[Int(1), Seq[Int(2), Int(3)]]"
    );
}

// ---------------------------------------------------------------------------
// Dictionaries
// ---------------------------------------------------------------------------

#[test]
fn a_typed_dictionary_is_a_sequence_of_key_value_tuples() {
    assert_eq!(
        value_of(r#"{"apple": 30, "banana": 10}"#, Some("{String: Int}")),
        r#"Seq[Tuple(String("apple"), Int(30)), Tuple(String("banana"), Int(10))]"#
    );
}

#[test]
fn a_dictionary_key_may_hold_a_colon_and_a_comma() {
    assert_eq!(
        value_of(r#"{"a:b, c": 1}"#, Some("{String: Int}")),
        r#"Seq[Tuple(String("a:b, c"), Int(1))]"#
    );
}

#[test]
fn a_dictionary_value_is_decoded_with_the_value_type() {
    assert_eq!(
        value_of(r#"{"xs": [1, 2], "ys": []}"#, Some("{String: [Int]}")),
        r#"Seq[Tuple(String("xs"), Seq[Int(1), Int(2)]), Tuple(String("ys"), Seq[])]"#
    );
}

#[test]
fn a_dictionary_value_holding_a_struct_is_split_at_the_first_top_level_colon() {
    assert_eq!(
        value_of(r#"{"p": S.P(x: 1)}"#, Some("{String: S.P}")),
        r#"Seq[Tuple(String("p"), Struct{Int(1)})]"#
    );
}

#[test]
fn an_untyped_dictionary_is_still_a_sequence_of_tuples() {
    assert_eq!(
        value_of(r#"{"a": 1}"#, None),
        r#"Seq[Tuple(Raw("a"), Int(1))]"#
    );
    assert_eq!(value_of("{}", None), "Seq[]");
}

#[test]
fn an_untyped_brace_form_without_a_colon_stays_raw() {
    assert_eq!(value_of("{abc}", None), r#"Raw("{abc}")"#);
}

// ---------------------------------------------------------------------------
// Structs and resources
// ---------------------------------------------------------------------------

#[test]
fn a_struct_records_its_field_values_in_order() {
    assert_eq!(
        value_of("S.Point(x: 3, y: -4)", Some("S.Point")),
        "Struct{Int(3), Int(-4)}"
    );
}

#[test]
fn a_struct_field_that_is_not_an_integer_is_a_string() {
    assert_eq!(
        value_of(
            r#"S.Line(a: S.Point(x: 1, y: 2), label: "hi, there")"#,
            Some("S.Line")
        ),
        r#"Struct{String("S.Point(x: 1, y: 2)"), String("\"hi, there\"")}"#
    );
}

#[test]
fn a_resource_handle_records_its_type_and_uuid() {
    assert_eq!(
        value_of("@Coin#7001", Some("@Coin")),
        r#"Struct{String("Coin"), Int(7001)}"#
    );
}

#[test]
fn a_resource_handle_with_an_owner_records_the_owner_too() {
    assert_eq!(
        value_of("@Vault#5001@0x01", Some("@Vault")),
        r#"Struct{String("Vault"), Int(5001), String("0x01")}"#
    );
}

#[test]
fn an_unparseable_resource_handle_falls_back_to_the_declared_type() {
    assert_eq!(
        value_of("<moved>", Some("@Coin")),
        r#"Struct{String("Coin"), Int(0)}"#
    );
    assert_eq!(
        value_of("@Coin#notanumber", Some("@Coin")),
        r#"Struct{String("Coin"), Int(0)}"#
    );
}

// ---------------------------------------------------------------------------
// Wide integers
// ---------------------------------------------------------------------------

#[test]
fn wide_integers_are_big_endian_magnitudes() {
    assert_eq!(value_of("0", Some("UInt256")), "BigInt([0])");
    assert_eq!(value_of("255", Some("UInt128")), "BigInt([255])");
    assert_eq!(value_of("256", Some("Int256")), "BigInt([1, 0])");
    assert_eq!(value_of("65535", Some("Word128")), "BigInt([255, 255])");
    assert_eq!(value_of("65536", Some("Word256")), "BigInt([1, 0, 0])");
    assert_eq!(
        value_of("18446744073709551616", Some("UInt256")),
        "BigInt([1, 0, 0, 0, 0, 0, 0, 0, 0])"
    );
}

#[test]
fn a_wide_integer_ignores_leading_zeros() {
    assert_eq!(value_of("000256", Some("UInt256")), "BigInt([1, 0])");
    assert_eq!(value_of("0000", Some("UInt256")), "BigInt([0])");
}

#[test]
fn a_negative_wide_integer_keeps_its_sign_apart_from_the_magnitude() {
    assert_eq!(value_of("-1", Some("Int128")), "BigInt(-[1])");
    assert_eq!(value_of("-300", Some("Int256")), "BigInt(-[1, 44])");
}

#[test]
fn a_wide_integer_without_digits_is_the_empty_magnitude() {
    assert_eq!(value_of("", Some("UInt256")), "BigInt([])");
}

// ---------------------------------------------------------------------------
// Addresses
// ---------------------------------------------------------------------------

#[test]
fn an_address_that_fits_a_signed_64_bit_integer_is_an_int() {
    assert_eq!(value_of("0x01", Some("Address")), "Int(1)");
    assert_eq!(value_of("0X10", Some("Address")), "Int(16)");
    assert_eq!(value_of("ff", Some("Address")), "Int(255)");
    assert_eq!(
        value_of("0x7fffffffffffffff", Some("Address")),
        format!("Int({})", i64::MAX)
    );
}

#[test]
fn an_address_above_the_signed_range_keeps_its_eight_bytes() {
    assert_eq!(
        value_of("0x8000000000000000", Some("Address")),
        "BigInt([128, 0, 0, 0, 0, 0, 0, 0])"
    );
    assert_eq!(
        value_of("0xffffffffffffffff", Some("Address")),
        "BigInt([255, 255, 255, 255, 255, 255, 255, 255])"
    );
}

#[test]
fn an_address_that_is_not_hex_stays_raw() {
    assert_eq!(value_of("0xnope", Some("Address")), r#"Raw("0xnope")"#);
}

// ---------------------------------------------------------------------------
// Fixed point
// ---------------------------------------------------------------------------

#[test]
fn a_fixed_point_value_is_scaled_by_ten_to_the_eighth() {
    assert_eq!(value_of("1.0", Some("UFix64")), "Int(100000000)");
    assert_eq!(value_of("0.25", Some("UFix64")), "Int(25000000)");
    assert_eq!(value_of("12.5", Some("Fix64")), "Int(1250000000)");
    assert_eq!(value_of("12", Some("Fix64")), "Int(1200000000)");
    assert_eq!(value_of("1.12345678", Some("UFix64")), "Int(112345678)");
}

#[test]
fn a_fixed_point_value_keeps_its_sign() {
    assert_eq!(value_of("-1.5", Some("Fix64")), "Int(-150000000)");
    assert_eq!(value_of("+1.5", Some("Fix64")), "Int(150000000)");
}

#[test]
fn a_fixed_point_value_may_omit_either_side_of_the_point() {
    assert_eq!(value_of(".5", Some("UFix64")), "Int(50000000)");
    assert_eq!(value_of("3.", Some("UFix64")), "Int(300000000)");
}

#[test]
fn a_fixed_point_value_that_is_not_a_decimal_stays_raw() {
    for bad in [
        "1.123456789",
        "1.2.3",
        "1a.5",
        "1.5e",
        "abc",
        "-",
        ".",
        "--1.5",
        "-+1.5",
    ] {
        assert_eq!(
            value_of(bad, Some("Fix64")),
            format!("Raw({bad:?})"),
            "{bad:?} is not a fixed-point literal"
        );
    }
}

#[test]
fn a_fixed_point_value_beyond_the_signed_range_stays_raw() {
    // UFix64.max scaled by 10^8 does not fit an i64.
    assert_eq!(
        value_of("184467440737.09551615", Some("UFix64")),
        r#"Raw("184467440737.09551615")"#
    );
}

// ---------------------------------------------------------------------------
// Paths
// ---------------------------------------------------------------------------

#[test]
fn a_path_records_its_domain_and_identifier() {
    for ty in [
        "Path",
        "StoragePath",
        "PublicPath",
        "PrivatePath",
        "CapabilityPath",
    ] {
        assert_eq!(
            value_of("/storage/Vault", Some(ty)),
            r#"Struct{String("storage"), String("Vault")}"#,
            "{ty}"
        );
    }
}

#[test]
fn a_path_without_an_identifier_records_an_empty_one() {
    assert_eq!(
        value_of("/public", Some("PublicPath")),
        r#"Struct{String("public"), String("")}"#
    );
}

// ---------------------------------------------------------------------------
// References and capabilities
// ---------------------------------------------------------------------------

#[test]
fn references_and_capabilities_keep_their_printed_form() {
    for (ty, mutable) in [
        ("&Vault", false),
        ("&[Int]", false),
        ("&{String: Int}", false),
        ("auth(Withdraw) &Vault", true),
        ("auth(Insert) &{String: Int}", true),
        ("Capability<&Vault>", false),
        ("Capability", false),
    ] {
        assert_eq!(
            value_of("/storage/Vault", Some(ty)),
            format!(r#"Ref(mutable={mutable}, String("/storage/Vault"))"#),
            "{ty}"
        );
    }
}

#[test]
fn a_reference_address_is_a_stable_63_bit_hash_of_the_printed_form() {
    let printed: Vec<String> = (0..32).map(|i| format!("/storage/Vault{i}")).collect();
    let addresses: Vec<u64> = printed
        .iter()
        .map(|p| reference_address(p, "&Vault"))
        .collect();
    for (p, a) in printed.iter().zip(&addresses) {
        assert_eq!(*a, reference_address(p, "Capability<&Vault>"), "stable");
        assert!(*a <= i64::MAX as u64, "{p}: {a:#x} has the sign bit set");
    }
    let distinct: std::collections::HashSet<u64> = addresses.iter().copied().collect();
    assert_eq!(
        distinct.len(),
        printed.len(),
        "distinct forms, distinct addresses"
    );
}

#[test]
fn a_reference_address_is_the_fnv1a_hash_without_its_top_bit() {
    // FNV-1a/64 of "a" is 0xaf63dc4c8601ec8c (the published test vector).
    assert_eq!(reference_address("a", "&Vault"), 0x2f63dc4c8601ec8c);
}

// ---------------------------------------------------------------------------
// Optionals and enums
// ---------------------------------------------------------------------------

#[test]
fn an_absent_optional_is_the_none_variant() {
    for absent in ["nil", "", "Optional()"] {
        assert_eq!(
            value_of(absent, Some("Int?")),
            "Variant(None, None)",
            "{absent:?}"
        );
    }
}

#[test]
fn a_present_optional_wraps_the_inner_value() {
    assert_eq!(value_of("5", Some("Int?")), "Variant(Some, Int(5))");
    assert_eq!(
        value_of("[1]", Some("[Int]?")),
        "Variant(Some, Seq[Int(1)])"
    );
    assert_eq!(value_of("true", Some("Bool?")), "Variant(Some, Bool(true))");
}

/// Only `T?` with a type before the `?` is an optional: a bare `?` names no
/// type, so its value is recorded by its printed form, not wrapped.
#[test]
fn a_bare_question_mark_is_not_an_optional_type() {
    for printed in ["nil", "5"] {
        let recorded = value_of(printed, Some("?"));
        assert!(
            !recorded.starts_with("Variant("),
            "{printed:?} typed `?` is not an optional: {recorded}"
        );
    }
}

#[test]
fn an_enum_case_is_a_variant_named_after_the_case() {
    assert_eq!(
        value_of("Color.red", Some("enum:Color:UInt8")),
        "Variant(Color.red, None)"
    );
    assert_eq!(
        value_of("Color.green", Some("enum:Color")),
        "Variant(Color.green, None)"
    );
}

// ---------------------------------------------------------------------------
// Scalars
// ---------------------------------------------------------------------------

#[test]
fn a_bool_is_a_bool() {
    assert_eq!(value_of("true", Some("Bool")), "Bool(true)");
    assert_eq!(value_of("false", Some("Bool")), "Bool(false)");
}

#[test]
fn a_bool_that_is_neither_true_nor_false_stays_raw() {
    assert_eq!(value_of("maybe", Some("Bool")), r#"Raw("maybe")"#);
}

#[test]
fn a_string_is_recorded_verbatim() {
    assert_eq!(
        value_of(r#""hello""#, Some("String")),
        r#"String("\"hello\"")"#
    );
    assert_eq!(value_of("42", Some("String")), r#"String("42")"#);
}

#[test]
fn integers_up_to_64_bits_are_ints() {
    for ty in [
        "Int", "Int8", "Int16", "Int32", "Int64", "UInt", "UInt8", "UInt16", "UInt32", "UInt64",
        "Word8", "Word16", "Word32", "Word64",
    ] {
        assert_eq!(value_of("-12", Some(ty)), "Int(-12)", "{ty}");
    }
}

#[test]
fn an_integer_outside_the_signed_range_stays_raw() {
    assert_eq!(
        value_of("18446744073709551615", Some("UInt64")),
        r#"Raw("18446744073709551615")"#
    );
}

#[test]
fn an_untyped_value_is_an_int_when_it_parses_and_raw_otherwise() {
    assert_eq!(value_of("42", None), "Int(42)");
    assert_eq!(value_of("hello", None), r#"Raw("hello")"#);
    assert_eq!(value_of("x", Some("Character")), r#"Raw("x")"#);
}

// ---------------------------------------------------------------------------
// Prints that are not the shape their type promises
// ---------------------------------------------------------------------------

#[test]
fn an_array_print_missing_a_bracket_has_no_elements() {
    assert_eq!(value_of("[1, 2", Some("[Int]")), "Seq[]");
    assert_eq!(value_of("1, 2]", Some("[Int]")), "Seq[]");
}

#[test]
fn a_dictionary_print_missing_a_brace_has_no_entries() {
    assert_eq!(value_of(r#"{"a": 1"#, Some("{String: Int}")), "Seq[]");
    assert_eq!(value_of(r#""a": 1}"#, Some("{String: Int}")), "Seq[]");
}

#[test]
fn an_untyped_print_missing_a_bracket_stays_raw() {
    assert_eq!(value_of("[1, 2", None), r#"Raw("[1, 2")"#);
    assert_eq!(value_of("1, 2]", None), r#"Raw("1, 2]")"#);
}

#[test]
fn an_enum_case_key_is_split_after_its_closing_parenthesis() {
    // Enum cases are valid dictionary keys and print as `Type(rawValue: n)`.
    assert_eq!(
        value_of(
            "{A.Color(rawValue: 1): 5, A.Color(rawValue: 2): 7}",
            Some("{A.Color: Int}")
        ),
        "Seq[Tuple(Struct{Int(1)}, Int(5)), Tuple(Struct{Int(2)}, Int(7))]"
    );
}

#[test]
fn a_value_of_an_unknown_type_is_still_recognised_by_its_shape() {
    assert_eq!(
        value_of("[1, 2]", Some("SomeFutureType")),
        "Seq[Int(1), Int(2)]"
    );
    assert_eq!(
        value_of(r#"{"a": 1}"#, Some("SomeFutureType")),
        r#"Seq[Tuple(Raw("a"), Int(1))]"#
    );
}

#[test]
fn a_string_holding_a_colon_and_a_closing_parenthesis_stays_a_string() {
    assert_eq!(
        value_of(r#""note: done)""#, Some("String")),
        r#"String("\"note: done)\"")"#
    );
}
