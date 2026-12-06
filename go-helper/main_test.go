package main

import (
	"bytes"
	"encoding/json"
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
