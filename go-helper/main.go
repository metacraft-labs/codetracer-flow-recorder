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
//	{"type":"return","value":"94","cadence_type":"Int"}
//	{"type":"event","name":"MyEvent","payload":"MyEvent(message: \"done\")"}
//	{"type":"error","message":"cadence execution error: ...","error_kind":"panic"}
package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/onflow/cadence"
	"github.com/onflow/cadence/ast"
	"github.com/onflow/cadence/common"
	"github.com/onflow/cadence/interpreter"
	"github.com/onflow/cadence/parser"
	"github.com/onflow/cadence/runtime"
	"github.com/onflow/cadence/sema"
	"github.com/onflow/cadence/stdlib"
	runtime_utils "github.com/onflow/cadence/test_utils/runtime_utils"
)

// TraceEvent represents a single NDJSON trace line.
type TraceEvent struct {
	Type string `json:"type"`
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
	// Column is the 1-based source column the step landed on, copied
	// from the Cadence AST `Position.Column` value (which is itself
	// 0-based in the Cadence runtime).  Emitted on every `step`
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
	Access      string     `json:"access,omitempty"`
	Script      bool       `json:"script,omitempty"`
	ErrorKind   string     `json:"error_kind,omitempty"`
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
	emitEvents = true
)

func emit(event TraceEvent) {
	_ = encoder.Encode(event)
}

type functionInfo struct {
	lineToName   map[int]string
	paramsByName map[string][]string
	accessByName map[string]string
	spans        []funcSpan
}

type funcSpan struct {
	start, end ast.Position
	name       string
	params     []string
	access     string
	returnType string
}

func returnTypeName(fn *ast.FunctionDeclaration) string {
	if fn == nil || fn.ReturnTypeAnnotation == nil || fn.ReturnTypeAnnotation.Type == nil {
		return ""
	}
	return fn.ReturnTypeAnnotation.Type.String()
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

func accessName(access ast.Access) string {
	if access == nil {
		return ""
	}
	if prim, ok := access.(ast.PrimitiveAccess); ok {
		return prim.Description()
	}
	return strings.TrimPrefix(strings.TrimSuffix(access.Keyword(), ")"), "access(")
}

func paramNames(fn *ast.FunctionDeclaration) []string {
	if fn == nil || fn.ParameterList == nil {
		return nil
	}
	var names []string
	for _, p := range fn.ParameterList.Parameters {
		if p == nil {
			continue
		}
		names = append(names, p.Identifier.Identifier)
	}
	return names
}

func indexFunctions(program *ast.Program) []funcSpan {
	var spans []funcSpan
	var visitMembers func(prefix string, members *ast.Members)
	addFn := func(prefix string, fn *ast.FunctionDeclaration) {
		if fn == nil {
			return
		}
		name := fn.Identifier.Identifier
		if name == "" {
			return
		}
		spans = append(spans, funcSpan{
			start:      fn.StartPos,
			end:        fn.EndPosition(nil),
			name:       prefix + name,
			params:     paramNames(fn),
			access:     accessName(fn.Access),
			returnType: returnTypeName(fn),
		})
	}
	addSpecial := func(prefix string, special *ast.SpecialFunctionDeclaration) {
		if special == nil || special.FunctionDeclaration == nil {
			return
		}
		fn := special.FunctionDeclaration
		name := fn.Identifier.Identifier
		if name == "" {
			name = special.Kind.Keywords()
		}
		spans = append(spans, funcSpan{
			start:      fn.StartPos,
			end:        fn.EndPosition(nil),
			name:       prefix + name,
			params:     paramNames(fn),
			access:     accessName(fn.Access),
			returnType: returnTypeName(fn),
		})
	}
	visitMembers = func(prefix string, members *ast.Members) {
		if members == nil {
			return
		}
		for _, fn := range members.Functions() {
			addFn(prefix, fn)
		}
		for _, special := range members.SpecialFunctions() {
			addSpecial(prefix, special)
		}
		for _, c := range members.Composites() {
			visitMembers(prefix+c.Identifier.Identifier+".", c.Members)
		}
		for _, i := range members.Interfaces() {
			visitMembers(prefix+i.Identifier.Identifier+".", i.Members)
		}
		for _, a := range members.Attachments() {
			visitMembers(prefix+a.Identifier.Identifier+".", a.Members)
		}
	}
	for _, fn := range program.FunctionDeclarations() {
		addFn("", fn)
	}
	for _, c := range program.CompositeDeclarations() {
		visitMembers(c.Identifier.Identifier+".", c.Members)
	}
	for _, i := range program.InterfaceDeclarations() {
		visitMembers(i.Identifier.Identifier+".", i.Members)
	}
	for _, a := range program.AttachmentDeclarations() {
		visitMembers(a.Identifier.Identifier+".", a.Members)
	}
	for _, tx := range program.TransactionDeclarations() {
		addSpecial("", tx.Prepare)
		addSpecial("", tx.Execute)
	}
	return spans
}

func parseProgram(source []byte) (*ast.Program, error) {
	return parser.ParseProgram(nil, source, parser.Config{})
}

func enclosingSpan(spans []funcSpan, pos ast.Position) *funcSpan {
	var best *funcSpan
	bestSize := -1
	for i := range spans {
		s := &spans[i]
		if pos.Offset < s.start.Offset || pos.Offset > s.end.Offset {
			continue
		}
		size := s.end.Offset - s.start.Offset
		if bestSize < 0 || size < bestSize {
			best, bestSize = s, size
		}
	}
	return best
}

// buildFunctionInfo parses the Cadence syntax tree to map each source line to
// the innermost enclosing function. Braces inside strings and comments do not
// affect the mapping, and a function written on one line is still recognised.
func buildFunctionInfo(source []byte) functionInfo {
	result := functionInfo{
		lineToName:   make(map[int]string),
		paramsByName: make(map[string][]string),
		accessByName: make(map[string]string),
	}
	program, err := parseProgram(source)
	if err != nil || program == nil {
		return result
	}
	spans := indexFunctions(program)
	result.spans = spans
	for _, s := range spans {
		if _, exists := result.paramsByName[s.name]; !exists {
			result.paramsByName[s.name] = s.params
		}
		if _, exists := result.accessByName[s.name]; !exists {
			result.accessByName[s.name] = s.access
		}
	}

	lines := strings.Split(string(source), "\n")
	offset := 0
	for i, line := range lines {
		lineNo := i + 1
		pos := ast.Position{Offset: offset, Line: lineNo, Column: 0}
		if span := enclosingSpan(spans, pos); span != nil {
			result.lineToName[lineNo] = span.name
		} else {
			// A line may start outside the function and still contain its body
			// (one-line functions). Probe the first non-space byte.
			trimmed := strings.TrimLeft(line, " \t")
			probe := ast.Position{Offset: offset + (len(line) - len(trimmed)), Line: lineNo}
			if span := enclosingSpan(spans, probe); span != nil {
				result.lineToName[lineNo] = span.name
			} else {
				result.lineToName[lineNo] = "main"
			}
		}
		offset += len(line) + 1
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

func shortAddress(addr common.Address) string {
	h := hex.EncodeToString(addr[:])
	h = strings.TrimLeft(h, "0")
	if h == "" {
		h = "0"
	}
	if len(h)%2 == 1 {
		h = "0" + h
	}
	return "0x" + h
}

func fileForLocation(loc common.Location, sources map[string]string) string {
	if loc == nil {
		return sourceFile
	}
	if path, ok := sources[loc.ID()]; ok {
		return path
	}
	return sourceFile
}

var stringImportAddresses = map[string]bool{}

func qualifyFunctionName(loc common.Location, name string) string {
	if addr, ok := loc.(common.AddressLocation); ok && name != "" && !strings.HasPrefix(name, "A.") {
		if stringImportAddresses[shortAddress(addr.Address)] {
			return name
		}
		return "A." + shortAddress(addr.Address) + "." + name
	}
	return name
}

func classifyError(err error) string {
	if err == nil {
		return ""
	}
	var panicErr stdlib.PanicError
	if errors.As(err, &panicErr) {
		return "panic"
	}
	var cond interpreter.ConditionError
	if errors.As(err, &cond) {
		switch cond.ConditionKind {
		case ast.ConditionKindPre:
			return "pre"
		case ast.ConditionKindPost:
			return "post"
		}
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "pre-condition failed"):
		return "pre"
	case strings.Contains(msg, "post-condition failed"):
		return "post"
	case strings.Contains(msg, "panic:"):
		return "panic"
	}
	return ""
}

type sourceLoader struct {
	mainPath string
	mainSrc  []byte
	rootDir  string
	files    map[string]string // location id -> path
	cache    map[string][]byte
}

func newSourceLoader(mainPath string, mainSrc []byte) *sourceLoader {
	root := filepath.Dir(mainPath)
	return &sourceLoader{
		mainPath: mainPath,
		mainSrc:  mainSrc,
		rootDir:  root,
		files:    map[string]string{},
		cache:    map[string][]byte{},
	}
}

func (l *sourceLoader) remember(loc common.Location, path string, code []byte) {
	if loc != nil {
		l.files[loc.ID()] = path
	}
	l.cache[path] = code
}

func (l *sourceLoader) readFile(path string) ([]byte, error) {
	if code, ok := l.cache[path]; ok {
		return code, nil
	}
	code, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	l.cache[path] = code
	return code, nil
}

func (l *sourceLoader) findRelative(rel string) (string, error) {
	rel = strings.TrimPrefix(rel, "./")
	candidates := []string{
		filepath.Join(l.rootDir, rel),
		filepath.Join(filepath.Dir(l.mainPath), rel),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			abs, _ := filepath.Abs(c)
			return abs, nil
		}
	}
	var found string
	_ = filepath.Walk(l.rootDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, string(filepath.Separator)+rel) || filepath.Base(path) == filepath.Base(rel) && strings.HasSuffix(path, rel) {
			found = path
			return filepath.SkipAll
		}
		if strings.HasSuffix(filepath.ToSlash(path), "/"+filepath.ToSlash(rel)) {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if found == "" {
		return "", fmt.Errorf("cannot resolve imported file %q next to %s (searched %s and its subfolders)", rel, l.mainPath, l.rootDir)
	}
	abs, _ := filepath.Abs(found)
	return abs, nil
}

func contractNameInSource(code []byte, name string) bool {
	program, err := parseProgram(code)
	if err != nil || program == nil {
		return strings.Contains(string(code), "contract "+name) || strings.Contains(string(code), "contract interface "+name)
	}
	for _, c := range program.CompositeDeclarations() {
		if c != nil && c.Identifier.Identifier == name {
			return true
		}
	}
	for _, i := range program.InterfaceDeclarations() {
		if i != nil && i.Identifier.Identifier == name {
			return true
		}
	}
	return false
}

var addressContractNames = map[string]string{}

func (l *sourceLoader) findAddressContract(loc common.AddressLocation) (string, []byte, error) {
	name := loc.Name
	if name == "" {
		name = addressContractNames[shortAddress(loc.Address)]
	}
	if name == "" {
		return "", nil, fmt.Errorf("address import %s does not name a contract; the Flow recorder resolves address imports from sibling .cdc files that declare the imported contract", shortAddress(loc.Address))
	}
	var matchPath string
	var matchCode []byte
	_ = filepath.Walk(l.rootDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || !strings.HasSuffix(path, ".cdc") {
			return nil
		}
		if path == l.mainPath {
			return nil
		}
		code, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		if contractNameInSource(code, name) {
			matchPath = path
			matchCode = code
			return filepath.SkipAll
		}
		return nil
	})
	if matchPath == "" {
		return "", nil, fmt.Errorf("no contract named %s for address import %s next to %s; place the contract in a sibling .cdc file as the repository examples do", name, shortAddress(loc.Address), l.mainPath)
	}
	abs, _ := filepath.Abs(matchPath)
	return abs, matchCode, nil
}

func (l *sourceLoader) getCode(loc runtime.Location) ([]byte, error) {
	switch typed := loc.(type) {
	case common.ScriptLocation:
		l.remember(typed, l.mainPath, l.mainSrc)
		return l.mainSrc, nil
	case common.StringLocation:
		path, err := l.findRelative(string(typed))
		if err != nil {
			return nil, err
		}
		code, err := l.readFile(path)
		if err != nil {
			return nil, err
		}
		l.remember(typed, path, code)
		return code, nil
	case common.AddressLocation:
		path, code, err := l.findAddressContract(typed)
		if err != nil {
			return nil, err
		}
		l.remember(typed, path, code)
		return code, nil
	case common.IdentifierLocation:
		path, err := l.findRelative(string(typed))
		if err != nil {
			return nil, err
		}
		code, err := l.readFile(path)
		if err != nil {
			return nil, err
		}
		l.remember(typed, path, code)
		return code, nil
	default:
		if loc != nil && loc.ID() == (common.ScriptLocation{0x1}).ID() {
			l.remember(loc, l.mainPath, l.mainSrc)
			return l.mainSrc, nil
		}
		return nil, fmt.Errorf("cannot load Cadence source for location %v", loc)
	}
}

type deployedContract struct {
	address    common.Address
	name       string
	code       []byte
	path       string
	fromString bool
}

func contractsInSource(code []byte) []string {
	program, err := parseProgram(code)
	if err != nil || program == nil {
		return nil
	}
	var names []string
	for _, c := range program.CompositeDeclarations() {
		if c != nil && c.CompositeKind == common.CompositeKindContract {
			names = append(names, c.Identifier.Identifier)
		}
	}
	return names
}

func addressFromShort(n uint64) common.Address {
	var addr common.Address
	for i := 0; i < 8; i++ {
		addr[len(addr)-1-i] = byte(n >> (8 * i))
	}
	return addr
}

func (l *sourceLoader) collectDeployments(source []byte) ([]deployedContract, map[string]common.AddressLocation, error) {
	program, err := parseProgram(source)
	if err != nil || program == nil {
		return nil, nil, err
	}
	var deployed []deployedContract
	stringMap := map[string]common.AddressLocation{}
	seen := map[string]bool{}
	nextSynthetic := uint64(0x42)

	var visit func(code []byte) error
	visit = func(code []byte) error {
		prog, err := parseProgram(code)
		if err != nil || prog == nil {
			return err
		}
		for _, imp := range prog.ImportDeclarations() {
			if imp == nil || imp.Location == nil {
				continue
			}
			switch loc := imp.Location.(type) {
			case common.StringLocation:
				path, err := l.findRelative(string(loc))
				if err != nil {
					return err
				}
				imported, err := l.readFile(path)
				if err != nil {
					return err
				}
				l.remember(loc, path, imported)
				if err := visit(imported); err != nil {
					return err
				}
				for _, name := range contractsInSource(imported) {
					key := path + ":" + name
					if seen[key] {
						continue
					}
					seen[key] = true
					addr := addressFromShort(nextSynthetic)
					nextSynthetic++
					stringImportAddresses[shortAddress(addr)] = true
					stringMap[string(loc)] = common.AddressLocation{Address: addr, Name: name}
					deployed = append(deployed, deployedContract{
						address: addr, name: name, code: imported, path: path, fromString: true,
					})
				}
			case common.AddressLocation:
				name := loc.Name
				if name == "" && len(imp.Identifiers) > 0 {
					name = imp.Identifiers[0].Identifier
				}
				if name != "" {
					addressContractNames[shortAddress(loc.Address)] = name
				}
				path, imported, err := l.findAddressContract(loc)
				if err != nil {
					return err
				}
				l.remember(loc, path, imported)
				if err := visit(imported); err != nil {
					return err
				}
				key := path + ":" + name
				if seen[key] {
					continue
				}
				seen[key] = true
				deployed = append(deployed, deployedContract{
					address: loc.Address, name: name, code: imported, path: path,
				})
			}
		}
		return nil
	}
	if err := visit(source); err != nil {
		return nil, nil, err
	}
	return deployed, stringMap, nil
}

func deployContracts(rt runtime.Runtime, iface *runtime_utils.TestRuntimeInterface, contracts []deployedContract, signer *common.Address) error {
	var txCounter uint64
	for _, c := range contracts {
		*signer = c.address
		tx := []byte(fmt.Sprintf(`
transaction {
    prepare(signer: auth(AddContract) &Account) {
        signer.contracts.add(name: %q, code: "%s".decodeHex())
    }
}
`, c.name, hex.EncodeToString(c.code)))
		id := atomic.AddUint64(&txCounter, 1)
		var locID [32]byte
		locID[31] = byte(id)
		err := rt.ExecuteTransaction(
			runtime.Script{Source: tx},
			runtime.Context{
				Interface: iface,
				Location:  common.TransactionLocation(locID),
			},
		)
		if err != nil {
			return fmt.Errorf("deploying contract %s from %s: %w", c.name, c.path, err)
		}
	}
	return nil
}

type capturedValue struct {
	value string
	typ   string
}

type frame struct {
	name          string
	retValue      string
	retType       string
	retTypeHint   string
	hasRet        bool
	returning     bool
	retExpr       ast.Expression
	locals        map[string]capturedValue
	nestedReturns []capturedValue
	nestedIdx     int
	seen          map[string]string
}

type statementTracer struct {
	debugger *interpreter.Debugger
	loader   *sourceLoader
	funcIdx  map[string]functionInfo
	frames   []frame
}

func (t *statementTracer) infoFor(inter *interpreter.Interpreter) functionInfo {
	id := "unknown"
	if inter != nil && inter.Location != nil {
		id = inter.Location.ID()
	}
	if info, ok := t.funcIdx[id]; ok {
		return info
	}
	var src []byte
	if path, ok := t.loader.files[id]; ok {
		src, _ = t.loader.readFile(path)
	}
	if len(src) == 0 && inter != nil && inter.Program != nil && inter.Program.Program != nil {
		info := functionInfo{
			lineToName:   map[int]string{},
			paramsByName: map[string][]string{},
			accessByName: map[string]string{},
			spans:        indexFunctions(inter.Program.Program),
		}
		for _, s := range info.spans {
			info.paramsByName[s.name] = s.params
			info.accessByName[s.name] = s.access
		}
		t.funcIdx[id] = info
		return info
	}
	info := buildFunctionInfo(src)
	t.funcIdx[id] = info
	return info
}

func (t *statementTracer) currentFunction(inter *interpreter.Interpreter, pos ast.Position) (string, *funcSpan) {
	info := t.infoFor(inter)
	if span := enclosingSpan(info.spans, pos); span != nil {
		return span.name, span
	}
	return "main", nil
}

func (t *statementTracer) emitReturn(fr frame) {
	ev := TraceEvent{Type: "return"}
	if fr.hasRet {
		ev.Value = fr.retValue
		ev.CadenceType = fr.retType
	}
	emit(ev)
}

func (t *statementTracer) popFrame() {
	if len(t.frames) == 0 {
		return
	}
	fr := t.frames[len(t.frames)-1]
	t.frames = t.frames[:len(t.frames)-1]
	if !fr.hasRet && fr.returning {
		if captured, ok := evalDeferred(fr.retExpr, &fr); ok {
			fr.hasRet = true
			fr.retValue = captured.value
			fr.retType = captured.typ
		}
	}
	if fr.hasRet && fr.retTypeHint != "" && fr.retTypeHint != "Void" && (fr.retType == "" || fr.retType == "Int") {
		fr.retType = fr.retTypeHint
	}
	t.emitReturn(fr)
	if fr.hasRet && len(t.frames) > 0 && t.frames[len(t.frames)-1].returning {
		parent := &t.frames[len(t.frames)-1]
		parent.nestedReturns = append(parent.nestedReturns, capturedValue{value: fr.retValue, typ: fr.retType})
	}
}

func (t *statementTracer) syncFrames(inter *interpreter.Interpreter, name string, span *funcSpan, activation *interpreter.VariableActivation) {
	// Script functions are invocations, so the interpreter call stack already
	// includes the current function. Depth is the number of active invocations.
	depth := len(inter.CallStack())
	if depth == 0 {
		depth = 1
	}
	for len(t.frames) > depth {
		t.popFrame()
	}
	if len(t.frames) == depth && t.frames[depth-1].name != name {
		t.popFrame()
	}
	for len(t.frames) < depth-1 {
		t.frames = append(t.frames, frame{name: "<host>", seen: map[string]string{}})
		emit(TraceEvent{Type: "call", Name: "<host>"})
	}
	if len(t.frames) < depth {
		info := t.infoFor(inter)
		params := info.paramsByName[name]
		if span != nil {
			params = span.params
		}
		qualified := qualifyFunctionName(inter.Location, name)
		args := traceArgsFromActivation(activation, params, inter)
		ev := TraceEvent{
			Type: "call",
			Name: qualified,
			Args: args,
		}
		if span != nil && span.access != "" && span.access != "not specified" {
			ev.Access = span.access
		} else if access := info.accessByName[name]; access != "" && access != "not specified" {
			ev.Access = access
		}
		if name == "main" && len(t.frames) == 0 {
			ev.Script = true
		}
		t.frames = append(t.frames, frame{name: name, seen: map[string]string{}})
		emit(ev)
	}
}

func snapshotLocals(activation *interpreter.VariableActivation, inter *interpreter.Interpreter) map[string]capturedValue {
	locals := map[string]capturedValue{}
	if activation == nil || inter == nil {
		return locals
	}
	for name, variable := range activation.FunctionValues() {
		val := variable.GetValue(inter)
		valueStr, typeStr, ok := safeFormatValueAndType(val, inter)
		if !ok || valueStr == "<uninitialized>" {
			continue
		}
		locals[name] = capturedValue{value: valueStr, typ: typeStr}
	}
	return locals
}

func containsInvocation(expr ast.Expression) bool {
	switch e := expr.(type) {
	case nil:
		return false
	case *ast.InvocationExpression:
		return true
	case *ast.MemberExpression:
		return containsInvocation(e.Expression)
	case *ast.BinaryExpression:
		return containsInvocation(e.Left) || containsInvocation(e.Right)
	case *ast.UnaryExpression:
		return containsInvocation(e.Expression)
	case *ast.CastingExpression:
		return containsInvocation(e.Expression)
	case *ast.IndexExpression:
		return containsInvocation(e.TargetExpression) || containsInvocation(e.IndexingExpression)
	default:
		return false
	}
}

func liveValue(expr ast.Expression, inter *interpreter.Interpreter) interpreter.Value {
	if expr == nil || inter == nil {
		return nil
	}
	switch e := expr.(type) {
	case *ast.IdentifierExpression:
		variable := inter.FindVariable(e.Identifier.Identifier)
		if variable == nil {
			return nil
		}
		return variable.GetValue(inter)
	case *ast.MemberExpression:
		recv := liveValue(e.Expression, inter)
		composite, ok := recv.(*interpreter.CompositeValue)
		if !ok || composite == nil {
			return nil
		}
		return composite.GetMember(inter, interpreter.EmptyLocationRange, e.Identifier.Identifier)
	default:
		return nil
	}
}

func integerLiteral(expr *ast.IntegerExpression) (string, bool) {
	if expr == nil {
		return "", false
	}
	if expr.Value != nil {
		return expr.Value.String(), true
	}
	if len(expr.PositiveLiteral) > 0 {
		return string(expr.PositiveLiteral), true
	}
	return "", false
}

func parseCapturedInt(v capturedValue) (*big.Int, bool) {
	n := new(big.Int)
	if _, ok := n.SetString(v.value, 10); !ok {
		return nil, false
	}
	return n, true
}

func applyBinary(op ast.Operation, left, right capturedValue) (capturedValue, bool) {
	if a, okA := parseCapturedInt(left); okA {
		if b, okB := parseCapturedInt(right); okB {
			out := new(big.Int)
			switch op {
			case ast.OperationPlus:
				out.Add(a, b)
			case ast.OperationMinus:
				out.Sub(a, b)
			case ast.OperationMul:
				out.Mul(a, b)
			case ast.OperationDiv:
				if b.Sign() == 0 {
					return capturedValue{}, false
				}
				out.Quo(a, b)
			case ast.OperationMod:
				if b.Sign() == 0 {
					return capturedValue{}, false
				}
				out.Rem(a, b)
			case ast.OperationEqual:
				return capturedValue{value: fmt.Sprintf("%t", a.Cmp(b) == 0), typ: "Bool"}, true
			case ast.OperationNotEqual:
				return capturedValue{value: fmt.Sprintf("%t", a.Cmp(b) != 0), typ: "Bool"}, true
			case ast.OperationLess:
				return capturedValue{value: fmt.Sprintf("%t", a.Cmp(b) < 0), typ: "Bool"}, true
			case ast.OperationGreater:
				return capturedValue{value: fmt.Sprintf("%t", a.Cmp(b) > 0), typ: "Bool"}, true
			case ast.OperationLessEqual:
				return capturedValue{value: fmt.Sprintf("%t", a.Cmp(b) <= 0), typ: "Bool"}, true
			case ast.OperationGreaterEqual:
				return capturedValue{value: fmt.Sprintf("%t", a.Cmp(b) >= 0), typ: "Bool"}, true
			default:
				return capturedValue{}, false
			}
			typ := left.typ
			if typ == "" {
				typ = "Int"
			}
			return capturedValue{value: out.String(), typ: typ}, true
		}
	}
	switch op {
	case ast.OperationEqual:
		return capturedValue{value: fmt.Sprintf("%t", left.value == right.value), typ: "Bool"}, true
	case ast.OperationNotEqual:
		return capturedValue{value: fmt.Sprintf("%t", left.value != right.value), typ: "Bool"}, true
	case ast.OperationPlus:
		if left.typ == "String" || right.typ == "String" {
			return capturedValue{value: left.value + right.value, typ: "String"}, true
		}
	}
	return capturedValue{}, false
}

func evalLive(expr ast.Expression, inter *interpreter.Interpreter, typeHint string) (capturedValue, bool) {
	if expr == nil {
		return capturedValue{typ: "Void"}, true
	}
	if val := liveValue(expr, inter); val != nil {
		valueStr, typeStr, ok := safeFormatValueAndType(val, inter)
		if ok && valueStr != "<uninitialized>" {
			return capturedValue{value: valueStr, typ: typeStr}, true
		}
	}
	switch e := expr.(type) {
	case *ast.IntegerExpression:
		lit, ok := integerLiteral(e)
		if !ok {
			return capturedValue{}, false
		}
		typ := "Int"
		if typeHint != "" && typeHint != "Void" {
			typ = typeHint
		}
		return capturedValue{value: lit, typ: typ}, true
	case *ast.StringExpression:
		return capturedValue{value: e.Value, typ: "String"}, true
	case *ast.BoolExpression:
		return capturedValue{value: fmt.Sprintf("%t", e.Value), typ: "Bool"}, true
	case *ast.UnaryExpression:
		inner, ok := evalLive(e.Expression, inter, typeHint)
		if !ok {
			return capturedValue{}, false
		}
		if e.Operation == ast.OperationNegate {
			n, ok := parseCapturedInt(inner)
			if !ok {
				return capturedValue{}, false
			}
			n.Neg(n)
			return capturedValue{value: n.String(), typ: inner.typ}, true
		}
		return capturedValue{}, false
	case *ast.BinaryExpression:
		left, ok := evalLive(e.Left, inter, "")
		if !ok {
			return capturedValue{}, false
		}
		right, ok := evalLive(e.Right, inter, "")
		if !ok {
			return capturedValue{}, false
		}
		return applyBinary(e.Operation, left, right)
	case *ast.CastingExpression:
		return evalLive(e.Expression, inter, typeHint)
	default:
		return capturedValue{}, false
	}
}

func evalDeferred(expr ast.Expression, fr *frame) (capturedValue, bool) {
	if fr == nil {
		return capturedValue{}, false
	}
	if expr == nil {
		return capturedValue{typ: "Void"}, true
	}
	switch e := expr.(type) {
	case *ast.IdentifierExpression:
		captured, ok := fr.locals[e.Identifier.Identifier]
		return captured, ok
	case *ast.IntegerExpression:
		lit, ok := integerLiteral(e)
		if !ok {
			return capturedValue{}, false
		}
		typ := "Int"
		if fr.retTypeHint != "" && fr.retTypeHint != "Void" {
			typ = fr.retTypeHint
		}
		return capturedValue{value: lit, typ: typ}, true
	case *ast.StringExpression:
		return capturedValue{value: e.Value, typ: "String"}, true
	case *ast.BoolExpression:
		return capturedValue{value: fmt.Sprintf("%t", e.Value), typ: "Bool"}, true
	case *ast.UnaryExpression:
		inner, ok := evalDeferred(e.Expression, fr)
		if !ok {
			return capturedValue{}, false
		}
		if e.Operation == ast.OperationNegate {
			n, ok := parseCapturedInt(inner)
			if !ok {
				return capturedValue{}, false
			}
			n.Neg(n)
			return capturedValue{value: n.String(), typ: inner.typ}, true
		}
		return capturedValue{}, false
	case *ast.BinaryExpression:
		left, ok := evalDeferred(e.Left, fr)
		if !ok {
			return capturedValue{}, false
		}
		right, ok := evalDeferred(e.Right, fr)
		if !ok {
			return capturedValue{}, false
		}
		return applyBinary(e.Operation, left, right)
	case *ast.InvocationExpression:
		if _, ok := evalDeferred(e.InvokedExpression, fr); e.InvokedExpression != nil && containsInvocation(e.InvokedExpression) && !ok {
			return capturedValue{}, false
		}
		for _, arg := range e.Arguments {
			if arg.Expression != nil {
				_, _ = evalDeferred(arg.Expression, fr)
			}
		}
		if fr.nestedIdx >= len(fr.nestedReturns) {
			return capturedValue{}, false
		}
		captured := fr.nestedReturns[fr.nestedIdx]
		fr.nestedIdx++
		return captured, true
	case *ast.MemberExpression:
		return evalDeferred(e.Expression, fr)
	case *ast.CastingExpression:
		return evalDeferred(e.Expression, fr)
	default:
		return capturedValue{}, false
	}
}

func beginReturn(stmt ast.Statement, inter *interpreter.Interpreter, activation *interpreter.VariableActivation, span *funcSpan, fr *frame) {
	ret, ok := stmt.(*ast.ReturnStatement)
	if !ok || fr == nil {
		return
	}
	fr.returning = true
	fr.retExpr = ret.Expression
	if span != nil {
		fr.retTypeHint = span.returnType
	}
	fr.locals = snapshotLocals(activation, inter)
	if ret.Expression == nil {
		fr.hasRet = true
		fr.retValue = ""
		fr.retType = "Void"
		return
	}
	if containsInvocation(ret.Expression) {
		return
	}
	if captured, ok := evalLive(ret.Expression, inter, fr.retTypeHint); ok {
		fr.hasRet = true
		fr.retValue = captured.value
		fr.retType = captured.typ
	}
}

func sourceIndex(src, name string) int {
	if src == "" || name == "" {
		return 1 << 30
	}
	idx := strings.Index(src, name)
	if idx < 0 {
		return 1 << 30
	}
	return idx
}

func (t *statementTracer) emitNewVariables(activation *interpreter.VariableActivation, inter *interpreter.Interpreter) {
	if activation == nil || len(t.frames) == 0 {
		return
	}
	fr := &t.frames[len(t.frames)-1]
	if fr.seen == nil {
		fr.seen = map[string]string{}
	}
	values := activation.FunctionValues()
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	src := ""
	if path, ok := t.loader.files[inter.Location.ID()]; ok {
		if code, err := t.loader.readFile(path); err == nil {
			src = string(code)
		}
	}
	if src == "" {
		src = string(t.loader.mainSrc)
	}
	// Emit in source order so a live recording matches the prepared NDJSON
	// variable sequence (a, b, sum_val, …) rather than map iteration order.
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if sourceIndex(src, names[j]) < sourceIndex(src, names[i]) {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	for _, name := range names {
		variable := values[name]
		val := variable.GetValue(inter)
		if val == nil {
			continue
		}
		valueStr, typeStr, ok := safeFormatValueAndType(val, inter)
		if !ok || valueStr == "<uninitialized>" {
			continue
		}
		if prev, seen := fr.seen[name]; seen && prev == valueStr {
			continue
		}
		fr.seen[name] = valueStr
		emit(TraceEvent{
			Type:        "variable",
			Name:        name,
			Value:       valueStr,
			CadenceType: typeStr,
		})
	}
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

	err = executeAndTrace(sourceBytes)
	if err != nil {
		os.Exit(1)
	}
}

func executeAndTrace(source []byte) (err error) {
	defer func() {
		if err != nil {
			emit(TraceEvent{
				Type:      "error",
				Message:   fmt.Sprintf("%v", err),
				ErrorKind: classifyError(err),
			})
		}
	}()

	location := common.ScriptLocation{0x1}
	loader := newSourceLoader(sourceFile, source)
	loader.remember(location, sourceFile, source)
	stringImportAddresses = map[string]bool{}
	addressContractNames = map[string]string{}
	emitEvents = false

	deployed, stringMap, err := loader.collectDeployments(source)
	if err != nil {
		return err
	}

	accountCodes := map[common.AddressLocation][]byte{}
	deploySigner := addressFromShort(1)
	ledger := runtime_utils.NewTestLedger(nil, nil)
	runtimeInterface := &runtime_utils.TestRuntimeInterface{
		Storage: ledger,
		OnGetCode: func(loc runtime.Location) ([]byte, error) {
			return loader.getCode(loc)
		},
		OnGetAccountContractCode: func(loc common.AddressLocation) ([]byte, error) {
			if code, ok := accountCodes[loc]; ok {
				return code, nil
			}
			for deployed, code := range accountCodes {
				if deployed.Address == loc.Address && (loc.Name == "" || deployed.Name == loc.Name) {
					return code, nil
				}
			}
			// Undeployed contracts must look absent so `contracts.add` can deploy them.
			return nil, nil
		},
		OnUpdateAccountContractCode: func(loc common.AddressLocation, code []byte) error {
			accountCodes[loc] = code
			loader.remember(loc, loader.files[loc.ID()], code)
			return nil
		},
		OnResolveLocation: func(identifiers []ast.Identifier, loc common.Location) ([]sema.ResolvedLocation, error) {
			if str, ok := loc.(common.StringLocation); ok {
				if mapped, found := stringMap[string(str)]; found {
					resolved := make([]sema.ResolvedLocation, 0, len(identifiers))
					for _, ident := range identifiers {
						resolved = append(resolved, sema.ResolvedLocation{
							Location:    common.AddressLocation{Address: mapped.Address, Name: ident.Identifier},
							Identifiers: []ast.Identifier{ident},
						})
					}
					if len(resolved) == 0 {
						resolved = append(resolved, sema.ResolvedLocation{Location: mapped})
					}
					return resolved, nil
				}
			}
			if addr, ok := loc.(common.AddressLocation); ok {
				resolved := make([]sema.ResolvedLocation, 0, len(identifiers))
				for _, ident := range identifiers {
					name := addr.Name
					if name == "" {
						name = ident.Identifier
					}
					resolved = append(resolved, sema.ResolvedLocation{
						Location:    common.AddressLocation{Address: addr.Address, Name: name},
						Identifiers: []ast.Identifier{ident},
					})
				}
				if len(resolved) > 0 {
					return resolved, nil
				}
			}
			return []sema.ResolvedLocation{{Location: loc, Identifiers: identifiers}}, nil
		},
		OnGetSigningAccounts: func() ([]runtime.Address, error) {
			return []runtime.Address{deploySigner}, nil
		},
		OnEmitEvent: func(event cadence.Event) error {
			if !emitEvents {
				return nil
			}
			emit(TraceEvent{
				Type:    "event",
				Name:    traceEventName(event),
				Payload: traceEventPayload(event),
			})
			return nil
		},
	}

	if len(deployed) > 0 {
		deployRT := runtime.NewInterpreterRuntime(runtime.Config{})
		if err := deployContracts(deployRT, runtimeInterface, deployed, &deploySigner); err != nil {
			return err
		}
		for _, c := range deployed {
			accountCodes[common.AddressLocation{Address: c.address, Name: c.name}] = c.code
			loader.remember(common.AddressLocation{Address: c.address, Name: c.name}, c.path, c.code)
		}
	}

	emitEvents = true
	debugger := interpreter.NewDebugger()
	rt := runtime.NewInterpreterRuntime(runtime.Config{Debugger: debugger})

	ctx := runtime.Context{
		Interface: runtimeInterface,
		Location:  location,
	}

	debugger.RequestPause()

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

	tracer := &statementTracer{
		debugger: debugger,
		loader:   loader,
		funcIdx:  map[string]functionInfo{},
	}

	stops := debugger.Stops()
	for {
		var stop interpreter.Stop
		select {
		case stop = <-stops:
		case result := <-resultCh:
			for len(tracer.frames) > 0 {
				tracer.popFrame()
			}
			return result.err
		}

		activation := debugger.CurrentActivation(stop.Interpreter)
		pos := stop.Statement.StartPosition()
		name, span := tracer.currentFunction(stop.Interpreter, pos)
		tracer.syncFrames(stop.Interpreter, name, span, activation)

		file := fileForLocation(stop.Interpreter.Location, loader.files)
		emit(TraceEvent{
			Type:   "step",
			File:   file,
			Line:   pos.Line,
			Column: pos.Column + 1,
		})

		if len(tracer.frames) > 0 {
			beginReturn(stop.Statement, stop.Interpreter, activation, span, &tracer.frames[len(tracer.frames)-1])
		}
		tracer.emitNewVariables(activation, stop.Interpreter)

		debugger.RequestPause()
		debugger.Continue()
	}
}
