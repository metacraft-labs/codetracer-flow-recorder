// Package main implements a helper program that executes Cadence source files
// using the real Cadence runtime/interpreter and emits NDJSON trace events
// on stdout for consumption by the Rust recorder.
//
// Usage:
//
//	cadence-trace-helper <source-file.cdc>
//
// Output format (one JSON object per line on stdout):
//
//	{"type":"step","file":"path.cdc","line":3}
//	{"type":"variable","name":"a","value":"10","cadence_type":"Int"}
//	{"type":"call","name":"compute","args":[{"name":"x","value":"10","cadence_type":"Int"}]}
//	{"type":"return","value":"94"}
//	{"type":"event","name":"MyEvent","payload":"MyEvent(message: \"done\")"}
//	{"type":"error","message":"cadence execution error: ..."}
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/onflow/cadence"
	"github.com/onflow/cadence/common"
	"github.com/onflow/cadence/interpreter"
	"github.com/onflow/cadence/runtime"
	runtime_utils "github.com/onflow/cadence/test_utils/runtime_utils"
)

// TraceEvent represents a single NDJSON trace line.
type TraceEvent struct {
	Type string `json:"type"`
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
	// Column is the 1-based source column the step landed on, copied
	// from the Cadence AST `Position.Column` value (which is itself
	// 1-based in the Cadence runtime).  Emitted on every `step`
	// event so the Rust recorder can forward the column through
	// `register_step_with_column` for column-aware replay
	// navigation.  Omitted (treated as `None` on the Rust side) when
	// the AST position is unavailable.
	Column      int        `json:"column,omitempty"`
	Name        string     `json:"name,omitempty"`
	Value       string     `json:"value,omitempty"`
	Payload     string     `json:"payload,omitempty"`
	CadenceType string     `json:"cadence_type,omitempty"`
	Message     string     `json:"message,omitempty"`
	Args        []TraceArg `json:"args,omitempty"`
}

// TraceArg is the helper-side schema for a staged CodeTracer call argument.
type TraceArg struct {
	Name        string `json:"name"`
	Value       string `json:"value"`
	CadenceType string `json:"cadence_type,omitempty"`
}

var (
	encoder    *json.Encoder
	sourceFile string
)

func emit(event TraceEvent) {
	_ = encoder.Encode(event)
}

type functionInfo struct {
	lineToName   map[int]string
	paramsByName map[string][]string
}

// parseFunctionSignature extracts the function name and formal parameter names
// from a single-line Cadence declaration such as `pub fun add(x: Int, y: Int)`
// or `init(balance: UInt64)`.
// It intentionally ignores parameter type syntax after `:` because values and
// resolved Cadence types are recovered from the live interpreter activation.
func parseFunctionSignature(trimmed string) (string, []string) {
	var rest string
	if idx := strings.Index(trimmed, "fun "); idx >= 0 {
		rest = trimmed[idx+4:]
	} else if strings.HasPrefix(trimmed, "init(") || strings.HasPrefix(trimmed, "init (") {
		rest = trimmed
	} else {
		return "", nil
	}

	openIdx := strings.Index(rest, "(")
	if openIdx < 0 {
		return "", nil
	}

	name := strings.TrimSpace(rest[:openIdx])
	if name == "" {
		return "", nil
	}

	closeIdx := strings.Index(rest[openIdx+1:], ")")
	if closeIdx < 0 {
		return name, nil
	}

	paramsText := rest[openIdx+1 : openIdx+1+closeIdx]
	if strings.TrimSpace(paramsText) == "" {
		return name, nil
	}

	var params []string
	for _, part := range strings.Split(paramsText, ",") {
		beforeType := strings.SplitN(part, ":", 2)[0]
		fields := strings.Fields(beforeType)
		if len(fields) > 0 {
			params = append(params, fields[len(fields)-1])
		}
	}

	return name, params
}

// buildFunctionInfo parses the source to create a mapping from line number
// to the enclosing function name and a function-name to formal-parameter map.
// Lines not inside any function map to "main".
func buildFunctionInfo(source []byte) functionInfo {
	lines := strings.Split(string(source), "\n")
	result := functionInfo{
		lineToName:   make(map[int]string),
		paramsByName: make(map[string][]string),
	}

	type funcRange struct {
		name       string
		startLine  int
		braceDepth int
	}
	type typeRange struct {
		name       string
		braceDepth int
	}

	var stack []funcRange
	var typeStack []typeRange
	braceDepth := 0

	for lineNum, line := range lines {
		lineNo := lineNum + 1 // 1-based
		trimmed := strings.TrimSpace(line)

		// Track enclosing struct / resource / contract declarations
		for _, kw := range []string{"resource ", "struct ", "contract "} {
			if idx := strings.Index(trimmed, kw); idx >= 0 && !strings.HasPrefix(trimmed, "//") {
				rest := strings.TrimSpace(trimmed[idx+len(kw):])
				fields := strings.FieldsFunc(rest, func(r rune) bool {
					return r == ' ' || r == '{' || r == ':' || r == '\t'
				})
				if len(fields) > 0 && fields[0] != "" {
					typeStack = append(typeStack, typeRange{
						name:       fields[0],
						braceDepth: braceDepth,
					})
				}
				break
			}
		}

		// Check for function declaration
		name, params := parseFunctionSignature(trimmed)
		if name != "" {
			if len(typeStack) > 0 {
				name = typeStack[len(typeStack)-1].name + "." + name
			}
			if _, exists := result.paramsByName[name]; !exists {
				result.paramsByName[name] = params
			}
			// Push function with the current brace depth (before counting this line)
			stack = append(stack, funcRange{
				name:       name,
				startLine:  lineNo,
				braceDepth: braceDepth,
			})
		}

		// Count braces on this line
		for _, ch := range line {
			if ch == '{' {
				braceDepth++
			} else if ch == '}' {
				braceDepth--
				// Check if we're closing a function
				if len(stack) > 0 && braceDepth == stack[len(stack)-1].braceDepth {
					stack = stack[:len(stack)-1]
				}
				if len(typeStack) > 0 && braceDepth == typeStack[len(typeStack)-1].braceDepth {
					typeStack = typeStack[:len(typeStack)-1]
				}
			}
		}

		// Assign the current function name to this line
		if len(stack) > 0 {
			result.lineToName[lineNo] = stack[len(stack)-1].name
		} else {
			result.lineToName[lineNo] = "main"
		}
	}

	return result
}

func safeFormatValueAndType(val interpreter.Value, interp *interpreter.Interpreter) (valueStr string, typeStr string, ok bool) {
	if val == nil {
		return "", "", false
	}
	defer func() {
		if r := recover(); r != nil {
			// Partially-initialized composite/resource inside init() can panic
			// inside runtime.ExportValue or String() when fields are still nil.
			if valueStr == "" {
				valueStr = "<uninitialized>"
			}
			if typeStr == "" {
				if st := val.StaticType(interp); st != nil {
					typeStr = stripScriptLocationPrefix(string(st.ID()))
				}
			}
			valueStr = stripScriptLocationPrefix(valueStr)
			ok = true
		}
	}()
	valueStr = stripScriptLocationPrefix(fmt.Sprintf("%v", val))
	cadenceVal, err := runtime.ExportValue(
		val,
		interp,
		interpreter.EmptyLocationRange,
	)
	if err == nil && cadenceVal != nil {
		typeStr = stripScriptLocationPrefix(cadenceVal.Type().ID())
	} else if st := val.StaticType(interp); st != nil {
		typeStr = stripScriptLocationPrefix(string(st.ID()))
	}
	if typeStr == "String" && len(valueStr) >= 2 && valueStr[0] == '"' && valueStr[len(valueStr)-1] == '"' {
		valueStr = valueStr[1 : len(valueStr)-1]
	}
	return valueStr, typeStr, true
}

func traceArgFromVariable(name string, variable interpreter.Variable, interp *interpreter.Interpreter) TraceArg {
	val := variable.GetValue(interp)
	valueStr, typeStr, _ := safeFormatValueAndType(val, interp)
	return TraceArg{
		Name:        name,
		Value:       valueStr,
		CadenceType: typeStr,
	}
}

func traceArgsFromActivation(
	activation *interpreter.VariableActivation,
	paramNames []string,
	interp *interpreter.Interpreter,
) []TraceArg {
	if activation == nil || len(paramNames) == 0 {
		return nil
	}

	values := activation.FunctionValues()
	args := make([]TraceArg, 0, len(paramNames))
	for _, name := range paramNames {
		variable, ok := values[name]
		if !ok {
			continue
		}
		args = append(args, traceArgFromVariable(name, variable, interp))
	}
	return args
}

func traceEventName(event cadence.Event) string {
	if event.EventType == nil {
		return "Unknown"
	}
	if event.EventType.QualifiedIdentifier != "" {
		return event.EventType.QualifiedIdentifier
	}
	return event.EventType.ID()
}

func stripScriptLocationPrefix(s string) string {
	// TestRuntimeInterface uses common.ScriptLocation{0x1}, whose Cadence
	// printed prefix is "s.0100000000000000000000000000000000000000000000000000000000000000.".
	const prefix = "s.0100000000000000000000000000000000000000000000000000000000000000."
	return strings.ReplaceAll(s, prefix, "")
}

func traceEventPayload(event cadence.Event) string {
	if event.EventType == nil {
		return stripScriptLocationPrefix(fmt.Sprintf("%v", event))
	}
	return stripScriptLocationPrefix(event.String())
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "usage: cadence-trace-helper <source-file.cdc>\n")
		os.Exit(1)
	}

	encoder = json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)

	sourceFile = os.Args[1]
	absPath, err := filepath.Abs(sourceFile)
	if err == nil {
		sourceFile = absPath
	}

	sourceBytes, err := os.ReadFile(sourceFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading source file: %v\n", err)
		os.Exit(1)
	}

	source := sourceBytes

	err = executeAndTrace(source)
	if err != nil {
		emit(TraceEvent{
			Type:    "error",
			Message: fmt.Sprintf("%v", err),
		})
	}
}

func executeAndTrace(source []byte) error {
	// Create a Debugger that will pause at every statement.
	debugger := interpreter.NewDebugger()

	// Set up the runtime with the debugger attached.
	config := runtime.Config{
		Debugger: debugger,
	}
	rt := runtime.NewInterpreterRuntime(config)

	// Use the test runtime interface which provides a minimal environment
	// suitable for script execution (no on-chain state needed).
	location := common.ScriptLocation{0x1}
	runtimeInterface := &runtime_utils.TestRuntimeInterface{
		Storage: runtime_utils.NewTestLedger(nil, nil),
		OnGetCode: func(loc runtime.Location) ([]byte, error) {
			return source, nil
		},
		OnEmitEvent: func(event cadence.Event) error {
			emit(TraceEvent{
				Type:    "event",
				Name:    traceEventName(event),
				Payload: traceEventPayload(event),
			})
			return nil
		},
	}

	ctx := runtime.Context{
		Interface: runtimeInterface,
		Location:  location,
	}

	// Request an immediate pause so the debugger stops at the first statement.
	debugger.RequestPause()

	// Run the script in a goroutine since ExecuteScript blocks until completion.
	// When execution finishes, the goroutine closes the done channel.
	type execResultT struct {
		value interface{}
		err   error
	}
	resultCh := make(chan execResultT, 1)

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				resultCh <- execResultT{err: fmt.Errorf("panic: %v", recovered)}
			}
		}()
		val, err := rt.ExecuteScript(runtime.Script{Source: source}, ctx)
		resultCh <- execResultT{val, err}
	}()

	// Track which function we're in by source line analysis.
	// The Cadence debugger's activation depth doesn't change between
	// function calls in all cases, so we detect function transitions
	// by watching for the source line to jump into a different function's
	// body (i.e., the line is within a different "fun" declaration).
	prevFuncName := ""
	var callStack []string

	// Pre-parse source to build a line→function map and formal-parameter map.
	funcInfo := buildFunctionInfo(source)

	// Read the first stop from the Stops() channel.
	stops := debugger.Stops()
	for {
		var stop interpreter.Stop
		select {
		case stop = <-stops:
			// Got a stop from the debugger.
		case result := <-resultCh:
			// Execution finished — emit returns for remaining stack frames.
			for len(callStack) > 0 {
				emit(TraceEvent{Type: "return"})
				callStack = callStack[:len(callStack)-1]
			}
			if result.value != nil {
				emit(TraceEvent{
					Type:  "return",
					Value: fmt.Sprintf("%v", result.value),
				})
			}
			return result.err
		}

		activation := debugger.CurrentActivation(stop.Interpreter)

		stmt := stop.Statement
		pos := stmt.StartPosition()
		currentFunc := funcInfo.lineToName[pos.Line]
		if currentFunc == "" {
			currentFunc = "main"
		}
		currentArgs := traceArgsFromActivation(
			activation,
			funcInfo.paramsByName[currentFunc],
			stop.Interpreter,
		)

		// Detect function transitions by comparing the current function
		// name (derived from source line) with the previous one.
		if currentFunc != prevFuncName {
			if prevFuncName == "" {
				// First statement — emit the initial function call.
				emit(TraceEvent{
					Type: "call",
					Name: currentFunc,
					Args: currentArgs,
				})
				callStack = append(callStack, currentFunc)
			} else {
				// Check if we're returning to a function already on the stack.
				returning := false
				for i := len(callStack) - 2; i >= 0; i-- {
					if callStack[i] == currentFunc {
						// Pop the call stack back to this function.
						for len(callStack) > 0 && callStack[len(callStack)-1] != currentFunc {
							emit(TraceEvent{Type: "return"})
							callStack = callStack[:len(callStack)-1]
						}
						returning = true
						break
					}
				}
				if !returning {
					// Entering a new function — emit call.
					emit(TraceEvent{
						Type: "call",
						Name: currentFunc,
						Args: currentArgs,
					})
					callStack = append(callStack, currentFunc)
				}
			}
			prevFuncName = currentFunc
		}

		// Cadence's `ast.Position.Column` is a 0-based byte count;
		// CTFS column-aware Step events use 1-based columns (see
		// `codetracer-trace-format-spec/trace-events.md` and the
		// EVM / Cairo recorders' identical `+ 1` adjustment).  We
		// convert on the helper side so the NDJSON column field is
		// already in the wire-format convention the Rust recorder
		// forwards verbatim through `register_step_with_column`.
		emit(TraceEvent{
			Type:   "step",
			File:   sourceFile,
			Line:   pos.Line,
			Column: pos.Column + 1,
		})

		// Extract local variables from the current activation.
		if activation != nil {
			for name, variable := range activation.FunctionValues() {
				val := variable.GetValue(stop.Interpreter)
				if val != nil {
					valueStr, typeStr, ok := safeFormatValueAndType(val, stop.Interpreter)
					if !ok || valueStr == "<uninitialized>" {
						continue
					}
					emit(TraceEvent{
						Type:        "variable",
						Name:        name,
						Value:       valueStr,
						CadenceType: typeStr,
					})
				}
			}
		}

		// Request another pause and continue execution so we stop at
		// the next statement.
		debugger.RequestPause()
		debugger.Continue()
	}
}
