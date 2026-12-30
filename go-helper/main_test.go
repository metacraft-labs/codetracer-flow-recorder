package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseFunctionSignature(t *testing.T) {
	tests := []struct {
		line       string
		wantName   string
		wantParams []string
	}{
		{
			line:       "access(all) fun add(x: Int, y: Int): Int {",
			wantName:   "add",
			wantParams: []string{"x", "y"},
		},
		{
			line:       "init(balance: UInt64) {",
			wantName:   "init",
			wantParams: []string{"balance"},
		},
		{
			line:       "access(all) fun deposit(from amount: UFix64) {",
			wantName:   "deposit",
			wantParams: []string{"amount"},
		},
		{
			line:       "init(_ owner: String, initial balance: UInt64) {",
			wantName:   "init",
			wantParams: []string{"owner", "balance"},
		},
	}

	for _, tc := range tests {
		gotName, gotParams := parseFunctionSignature(tc.line)
		if gotName != tc.wantName {
			t.Errorf("parseFunctionSignature(%q) name = %q, want %q", tc.line, gotName, tc.wantName)
		}
		if len(gotParams) != len(tc.wantParams) {
			t.Fatalf("parseFunctionSignature(%q) params = %v, want %v", tc.line, gotParams, tc.wantParams)
		}
		for i := range gotParams {
			if gotParams[i] != tc.wantParams[i] {
				t.Errorf("parseFunctionSignature(%q) param[%d] = %q, want %q", tc.line, i, gotParams[i], tc.wantParams[i])
			}
		}
	}
}

func TestBuildFunctionInfoEnclosingTypes(t *testing.T) {
	src := `access(all) struct Account {
    access(all) var owner: String
    access(all) var balance: Int

    init(owner: String, balance: Int) {
        self.owner = owner
        self.balance = balance
    }

    access(all) fun deposit(_ amount: Int): Int {
        self.balance = self.balance + amount
        return self.balance
    }
}

access(all) fun main(): Int {
    let a = Account(owner: "alice", balance: 10)
    return a.deposit(5)
}
`
	info := buildFunctionInfo([]byte(src))

	if got := info.lineToName[6]; got != "Account.init" {
		t.Errorf("line 6 function = %q, want %q", got, "Account.init")
	}
	if got := info.lineToName[11]; got != "Account.deposit" {
		t.Errorf("line 11 function = %q, want %q", got, "Account.deposit")
	}
	if got := info.lineToName[17]; got != "main" {
		t.Errorf("line 17 function = %q, want %q", got, "main")
	}

	if params := info.paramsByName["Account.init"]; len(params) != 2 || params[0] != "owner" || params[1] != "balance" {
		t.Errorf("Account.init params = %v, want [owner balance]", params)
	}
	if params := info.paramsByName["Account.deposit"]; len(params) != 1 || params[0] != "amount" {
		t.Errorf("Account.deposit params = %v, want [amount]", params)
	}
}

func TestStripScriptLocationPrefix(t *testing.T) {
	raw := "s.0100000000000000000000000000000000000000000000000000000000000000.Vault(balance: 100)"
	got := stripScriptLocationPrefix(raw)
	want := "Vault(balance: 100)"
	if got != want {
		t.Errorf("stripScriptLocationPrefix(%q) = %q, want %q", raw, got, want)
	}
}

func TestExecuteAndTraceStructInitAndStrings(t *testing.T) {
	src := `access(all) struct Vault {
    access(all) var label: String
    access(all) var balance: Int

    init(label: String, initial balance: Int) {
        self.label = label
        self.balance = balance
    }

    access(all) fun add(_ delta: Int): Int {
        self.balance = self.balance + delta
        return self.balance
    }
}

access(all) fun main(): Int {
    let name: String = "treasury"
    let v = Vault(label: name, initial: 40)
    return v.add(2)
}
`
	var buf bytes.Buffer
	oldEncoder := encoder
	oldSourceFile := sourceFile
	encoder = json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	sourceFile = "test.cdc"
	defer func() {
		encoder = oldEncoder
		sourceFile = oldSourceFile
	}()

	if err := executeAndTrace([]byte(src)); err != nil {
		t.Fatalf("executeAndTrace failed (regression: init() panic?): %v", err)
	}

	var events []TraceEvent
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var ev TraceEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		events = append(events, ev)
	}

	sawInitCall := false
	sawAddCall := false
	sawUnquotedName := false

	const scriptPrefix = "s.0100000000000000000000000000000000000000000000000000000000000000."
	for _, ev := range events {
		if strings.Contains(ev.Value, scriptPrefix) || strings.Contains(ev.CadenceType, scriptPrefix) || strings.Contains(ev.Payload, scriptPrefix) {
			t.Errorf("script location prefix leaked in event: %+v", ev)
		}
		if ev.Type == "call" && ev.Name == "Vault.init" {
			sawInitCall = true
		}
		if ev.Type == "call" && ev.Name == "Vault.add" {
			sawAddCall = true
		}
		if ev.Type == "variable" && ev.Name == "name" && ev.CadenceType == "String" {
			if ev.Value == "treasury" {
				sawUnquotedName = true
			} else if strings.HasPrefix(ev.Value, "\"") {
				t.Errorf("String variable retained outer quotes: %q", ev.Value)
			}
		}
	}

	if !sawInitCall {
		t.Errorf("expected call event for Vault.init")
	}
	if !sawAddCall {
		t.Errorf("expected call event for Vault.add")
	}
	if !sawUnquotedName {
		t.Errorf("expected unquoted String variable name=\"treasury\"")
	}
}

type liveEvent struct {
	Type        string `json:"type"`
	File        string `json:"file"`
	Name        string `json:"name"`
	Value       string `json:"value"`
	CadenceType string `json:"cadence_type"`
	Message     string `json:"message"`
	Access      string `json:"access"`
	ErrorKind   string `json:"error_kind"`
	Script      bool   `json:"script"`
}

func collectTrace(t *testing.T, src string, sourceName string) ([]liveEvent, error) {
	t.Helper()
	var buf bytes.Buffer
	oldEncoder := encoder
	oldSourceFile := sourceFile
	encoder = json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	sourceFile = sourceName
	defer func() {
		encoder = oldEncoder
		sourceFile = oldSourceFile
	}()

	err := executeAndTrace([]byte(src))
	var events []liveEvent
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var ev liveEvent
		if jsonErr := json.Unmarshal([]byte(line), &ev); jsonErr != nil {
			t.Fatalf("invalid JSON line %q: %v", line, jsonErr)
		}
		events = append(events, ev)
	}
	return events, err
}

func collectTraceFile(t *testing.T, path string) ([]liveEvent, error) {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("abs %s: %v", path, err)
	}
	return collectTrace(t, string(src), abs)
}

func TestLiveHelperReturnValuesMatchPreparedNestedCalls(t *testing.T) {
	path := filepath.Join("..", "test-programs", "cadence", "nested_calls_test.cdc")
	events, err := collectTraceFile(t, path)
	if err != nil {
		t.Fatalf("executeAndTrace failed: %v", err)
	}

	var returns []liveEvent
	for _, ev := range events {
		if ev.Type == "return" {
			returns = append(returns, ev)
		}
	}
	want := []string{"13", "13", "113", "113", "113"}
	if len(returns) != len(want) {
		t.Fatalf("return count = %d, want %d; returns=%+v", len(returns), len(want), returns)
	}
	for i, value := range want {
		if returns[i].Value != value {
			t.Errorf("return[%d] value = %q, want %q (prepared nested_calls_test.ndjson)", i, returns[i].Value, value)
		}
		if returns[i].CadenceType != "Int" {
			t.Errorf("return[%d] cadence_type = %q, want Int", i, returns[i].CadenceType)
		}
	}
}

func TestLiveHelperRecursiveFactCalls(t *testing.T) {
	src := `access(all) fun fact(n: Int): Int {
    if n <= 1 {
        return 1
    }
    return n * fact(n: n - 1)
}

access(all) fun main(): Int {
    return fact(n: 3)
}
`
	events, err := collectTrace(t, src, "fact.cdc")
	if err != nil {
		t.Fatalf("executeAndTrace failed: %v", err)
	}
	factCalls := 0
	for _, ev := range events {
		if ev.Type == "call" && ev.Name == "fact" {
			factCalls++
		}
	}
	if factCalls != 3 {
		t.Errorf("fact(3) produced %d fact calls, want 3 (one per interpreter invocation)", factCalls)
	}
	var returns []string
	for _, ev := range events {
		if ev.Type == "return" {
			returns = append(returns, ev.Value)
		}
	}
	want := []string{"1", "2", "6", "6"}
	if len(returns) != len(want) {
		t.Fatalf("fact(3) returns = %v, want %v", returns, want)
	}
	for i, value := range want {
		if returns[i] != value {
			t.Errorf("fact(3) return[%d] = %q, want %q", i, returns[i], value)
		}
	}
}

func TestLiveHelperOneLineFunctionIsKnown(t *testing.T) {
	src := `access(all) fun add(x: Int): Int { return x + 1 }

access(all) fun main(): Int {
    return add(x: 1)
}
`
	events, err := collectTrace(t, src, "oneline.cdc")
	if err != nil {
		t.Fatalf("executeAndTrace failed: %v", err)
	}
	sawAdd := false
	for _, ev := range events {
		if ev.Type == "call" && ev.Name == "add" {
			sawAdd = true
		}
	}
	if !sawAdd {
		t.Errorf("expected a call event for one-line function add; events=%+v", events)
	}
	var returns []liveEvent
	for _, ev := range events {
		if ev.Type == "return" {
			returns = append(returns, ev)
		}
	}
	if len(returns) < 1 || returns[0].Value != "2" {
		t.Errorf("one-line add must return 2 on its own return event; returns=%+v", returns)
	}
}

func TestLiveHelperUInt64LiteralReturnType(t *testing.T) {
	path := filepath.Join("..", "test-programs", "cadence", "scripts_test.cdc")
	events, err := collectTraceFile(t, path)
	if err != nil {
		t.Fatalf("scripts_test recording failed: %v", err)
	}
	var returns []liveEvent
	for _, ev := range events {
		if ev.Type == "return" {
			returns = append(returns, ev)
		}
	}
	if len(returns) < 2 {
		t.Fatalf("expected floor_price and main returns; events=%+v", events)
	}
	if returns[0].Value != "12345" || returns[0].CadenceType != "UInt64" {
		t.Errorf("floor_price return = %+v, want value 12345 type UInt64 (prepared scripts_test.ndjson)", returns[0])
	}
	if returns[1].Value != "12345" || returns[1].CadenceType != "UInt64" {
		t.Errorf("main return = %+v, want value 12345 type UInt64", returns[1])
	}
}

func TestLiveHelperImportSiblingContract(t *testing.T) {
	dir := t.TempDir()
	market := filepath.Join(dir, "scripts_test_market.cdc")
	script := filepath.Join(dir, "scripts_test.cdc")
	if err := os.WriteFile(market, []byte(`access(all) contract MarketContract {
    access(all) fun floor_price(): UInt64 {
        return 12345
    }
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte(`import MarketContract from "scripts_test_market.cdc"

access(all) fun main(): UInt64 {
    let floor: UInt64 = MarketContract.floor_price()
    return floor
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	events, err := collectTraceFile(t, script)
	if err != nil {
		t.Fatalf("recording examples/cadence/scripts_test.cdc equivalent failed: %v", err)
	}
	sawFloor := false
	sawImportedStep := false
	for _, ev := range events {
		if ev.Type == "call" && ev.Name == "MarketContract.floor_price" {
			sawFloor = true
		}
		if ev.Type == "step" && strings.HasSuffix(ev.File, "scripts_test_market.cdc") {
			sawImportedStep = true
		}
	}
	if !sawFloor {
		t.Errorf("expected call MarketContract.floor_price; events=%+v", events)
	}
	if !sawImportedStep {
		t.Errorf("expected a step in scripts_test_market.cdc; events=%+v", events)
	}
}

func TestLiveHelperFailedScriptEmitsError(t *testing.T) {
	src := `access(all) fun main(): Int {
    panic("boom")
}
`
	_, err := collectTrace(t, src, "panic.cdc")
	if err == nil {
		t.Fatal("executeAndTrace of a panicking script returned nil error")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "panic.cdc")
	if writeErr := os.WriteFile(path, []byte(src), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	cmd := exec.Command("go", "run", ".", path)
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		t.Fatalf("helper exited 0 for a panicking script; output:\n%s", out)
	}
	if !strings.Contains(string(out), `"type":"error"`) {
		t.Errorf("expected an error event for a panicking script; output:\n%s", out)
	}
	if !strings.Contains(string(out), `"error_kind":"panic"`) {
		t.Errorf("panic error_kind missing; output:\n%s", out)
	}
}

func TestLiveHelperFailedScriptProcessExitsNonZero(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "panic.cdc")
	if err := os.WriteFile(path, []byte(`access(all) fun main(): Int {
    panic("boom")
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", ".", path)
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("helper exited 0 for a panicking script; output:\n%s", out)
	}
	if !strings.Contains(string(out), `"type":"error"`) {
		t.Errorf("helper output missing error event:\n%s", out)
	}
}

func TestLiveHelperEmitsScriptAccessAndErrorKind(t *testing.T) {
	src := `access(all) fun main(): Int {
    return 1
}
`
	events, err := collectTrace(t, src, "script.cdc")
	if err != nil {
		t.Fatalf("executeAndTrace failed: %v", err)
	}
	if len(events) == 0 || events[0].Type != "call" {
		t.Fatalf("expected first event to be the script entry call; events=%+v", events)
	}
	if !events[0].Script {
		t.Errorf("script entry call missing script:true")
	}
	if events[0].Access != "all" {
		t.Errorf("script entry call access = %q, want all", events[0].Access)
	}

	preSrc := `access(all) fun divide(b: Int): Int {
    pre {
        b != 0: "denominator must be non-zero"
    }
    return 10 / b
}

access(all) fun main(): Int {
    return divide(b: 0)
}
`
	preEvents, preErr := collectTrace(t, preSrc, "pre.cdc")
	if preErr == nil {
		t.Fatal("precondition failure returned nil error")
	}
	sawPre := false
	for _, ev := range preEvents {
		if ev.Type == "error" && ev.ErrorKind == "pre" {
			sawPre = true
		}
	}
	if !sawPre {
		t.Errorf("expected error_kind=pre; events=%+v", preEvents)
	}
}

func TestLiveHelperAddressImportUsesSiblingContracts(t *testing.T) {
	path := filepath.Join("..", "test-programs", "cadence", "contracts_imports_test.cdc")
	events, err := collectTraceFile(t, path)
	if err != nil {
		t.Fatalf("address import recording failed: %v", err)
	}
	sawA, sawB := false, false
	for _, ev := range events {
		if ev.Type == "call" && strings.Contains(ev.Name, "ContractA.foo") {
			sawA = true
		}
		if ev.Type == "call" && strings.Contains(ev.Name, "ContractB.bar") {
			sawB = true
		}
	}
	if !sawA || !sawB {
		t.Errorf("expected calls into ContractA.foo and ContractB.bar; events=%+v", events)
	}
}

func TestBuildFunctionInfoFromSyntaxTreeIgnoresBracesInStrings(t *testing.T) {
	src := `access(all) fun label(): String {
    let s = "not a brace }"
    return s
}

access(all) fun main(): String {
    return label()
}
`
	info := buildFunctionInfo([]byte(src))
	if got := info.lineToName[3]; got != "label" {
		t.Errorf("line 3 function = %q, want label (brace inside a string must not close the function)", got)
	}
}
