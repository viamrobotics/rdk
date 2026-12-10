// Package inlinegen assembles inline-module source from the per-API stub
// sections in an inline-module catalog. It has no CLI dependencies so the CLI
// catalog tooling and the app backend can both import it.
package inlinegen

import (
	"fmt"
	"sort"
	"strings"
)

// Section is one API's piece of an inline-module catalog: its imports and the
// method stubs whose receiver is the ${inline_...} sentinel. JSON tags match the
// catalog so a caller can unmarshal catalog stub sections straight into it.
type Section struct {
	API             string `json:"api"`
	ResourceType    string `json:"resource_type"`
	ResourceSubtype string `json:"resource_subtype"`
	Imports         string `json:"imports"`
	Methods         string `json:"methods"`
	MainModels      string `json:"main_models"`
}

// compositeGoShell is the shell for a model served over several APIs via
// resource.Compose. AssembleGoComposite fills the ${inline_*} slots from the
// selected APIs' sections: non-colliding methods land on the shared core, and
// each API that owns a colliding method (e.g. Position on motor vs gantry) gets
// a facade over the core. Name tokens are left for the caller to substitute.
const compositeGoShell = `package ${inline_module_name_lower}

import (
${inline_imports}
)

// IMPORTANT: Do not change the model name triplet, the struct names, or the public function names below.
// The platform uses these auto-generated values to identify your module.
var (
	${inline_model_name_pascal} = resource.NewModel("${inline_namespace}", "${inline_module_name}", "${inline_model_name}")
	errUnimplemented            = errors.New("unimplemented")
)

func init() {
	resource.RegisterMultiAPI(
		[]resource.API{${inline_apis}},
		${inline_model_name_pascal},
		resource.Registration[resource.Resource, Config]{
			Constructor: new${inline_module_name_pascal}${inline_model_name_pascal},
		},
	)
}

type Config struct {
}

// Validate ensures all parts of the config are valid and important fields exist.
func (cfg Config) Validate(path string) (deps, optionalDeps []string, err error) {
	return
}

// ${inline_module_name_camel}${inline_model_name_pascal}Core holds shared state and every
// non-colliding method. Each API facade embeds it, so the methods here satisfy every served API.
type ${inline_module_name_camel}${inline_model_name_pascal}Core struct {
	resource.AlwaysRebuild
	resource.Named

	logger logging.Logger
	cfg    Config

	cancelCtx  context.Context
	cancelFunc func()
}

func (s *${inline_module_name_camel}${inline_model_name_pascal}Core) Close(context.Context) error {
	s.cancelFunc()
	return nil
}

${inline_core_methods}
${inline_facades}
func new${inline_module_name_pascal}${inline_model_name_pascal}(
	_ context.Context,
	_ resource.Dependencies,
	rawConf resource.Config,
	logger logging.Logger,
) (resource.Resource, error) {
	conf, err := resource.NativeConfig[Config](rawConf)
	if err != nil {
		return nil, err
	}

	cancelCtx, cancelFunc := context.WithCancel(context.Background())
	core := &${inline_module_name_camel}${inline_model_name_pascal}Core{
		Named:      rawConf.ResourceName().AsNamed(),
		logger:     logger,
		cfg:        conf,
		cancelCtx:  cancelCtx,
		cancelFunc: cancelFunc,
	}

	return resource.Compose(
${inline_compose_subs}
	)
}
`

// goReceiver is the receiver type the catalog's method blocks carry. Composite
// assembly rewrites it to the core or a facade type.
const goReceiver = "${inline_module_name_camel}${inline_model_name_pascal}"

// AssembleGoComposite fills the composite Go shell from the selected APIs'
// sections. Name tokens are left as ${inline_*} for the caller to substitute,
// exactly like the single-API shell.
func AssembleGoComposite(sections []Section) (string, error) {
	if len(sections) < 2 {
		return "", fmt.Errorf("composite needs at least two APIs, got %d", len(sections))
	}
	colliding := collidingMethods(sections)
	coreReceiver := goReceiver + "Core"

	var coreMethods []string
	seenCore := map[string]bool{"Name": true, "Close": true}

	var facades []string
	var composeSubs []string
	var apis []string

	for _, section := range sections {
		alias := goAPIAlias(section)
		apis = append(apis, alias+".API")

		var facadeMethods []string
		for _, block := range methodBlocks(section.Methods) {
			name := methodName(block)
			if name == "" {
				continue
			}
			if colliding[name] {
				facadeMethods = append(facadeMethods,
					strings.ReplaceAll(block, goReceiver, facadeTypeName(section)))
				continue
			}
			if seenCore[name] {
				continue
			}
			seenCore[name] = true
			coreMethods = append(coreMethods, strings.ReplaceAll(block, goReceiver, coreReceiver))
		}

		if len(facadeMethods) == 0 {
			composeSubs = append(composeSubs, fmt.Sprintf("\t\t%s.AsSub(core),", alias))
			continue
		}
		facade := fmt.Sprintf("type %s struct {\n\t*%s\n}\n\n%s\n",
			facadeTypeName(section), coreReceiver, strings.Join(facadeMethods, "\n\n"))
		facades = append(facades, facade)
		composeSubs = append(composeSubs,
			fmt.Sprintf("\t\t%s.AsSub(&%s{%s: core}),", alias, facadeTypeName(section), coreReceiver))
	}

	content := compositeGoShell
	content = strings.Replace(content, "${inline_imports}", mergeGoImports(sections), 1)
	content = strings.Replace(content, "${inline_apis}", strings.Join(apis, ", "), 1)
	content = strings.Replace(content, "${inline_core_methods}", strings.Join(coreMethods, "\n\n"), 1)
	content = strings.Replace(content, "${inline_facades}", strings.Join(facades, "\n"), 1)
	content = strings.Replace(content, "${inline_compose_subs}", strings.Join(composeSubs, "\n"), 1)
	return content, nil
}

// methodSignature returns a method block's signature with the receiver removed,
// so the same method on two APIs compares equal only when it is truly shareable.
func methodSignature(block string) string {
	first := funcLine(block)
	closeIdx := strings.IndexByte(first, ')')
	if closeIdx < 0 {
		return strings.TrimSpace(first)
	}
	return strings.TrimSpace(first[closeIdx+1:])
}

// collidingMethods returns the method names that appear on more than one of the
// selected APIs with different signatures. Those cannot share one struct, so
// each API serves its own copy from a facade.
func collidingMethods(sections []Section) map[string]bool {
	sigs := map[string]map[string]bool{}
	for _, section := range sections {
		for _, block := range methodBlocks(section.Methods) {
			name := methodName(block)
			if name == "" {
				continue
			}
			if sigs[name] == nil {
				sigs[name] = map[string]bool{}
			}
			sigs[name][methodSignature(block)] = true
		}
	}
	colliding := map[string]bool{}
	for name, bySig := range sigs {
		if len(bySig) > 1 {
			colliding[name] = true
		}
	}
	return colliding
}

func isIdentByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// goAPIAlias is the import alias a section uses for its API package, read from
// its main-models line "resource.APIModel{ motor.API, ... }". The ".API"
// selector is matched at an identifier boundary so "resource.APIModel" is skipped.
func goAPIAlias(section Section) string {
	s := section.MainModels
	for i := 0; i+4 <= len(s); i++ {
		if s[i:i+4] != ".API" {
			continue
		}
		if i+4 < len(s) && isIdentByte(s[i+4]) {
			continue
		}
		start := i
		for start > 0 && isIdentByte(s[start-1]) {
			start--
		}
		if start < i {
			return s[start:i]
		}
	}
	return section.ResourceSubtype
}

func facadeTypeName(section Section) string {
	return "inline" + toPascal(section.ResourceSubtype) + "Facade"
}

// mergeGoImports unions the sections' import lines plus the always-needed shell imports, sorted.
// It de-duplicates by package path, so a path imported both plain and aliased (e.g. camera for its
// own API and for another API's NamedImage signatures) lands once; and it drops an import whose
// package name is already taken by a different path, since two imports cannot share a name. The
// shell imports are authoritative, so a section's "errors" from github.com/pkg/errors yields to the
// standard library's. A dropped import is one the stub methods do not reference.
func mergeGoImports(sections []Section) string {
	base := []string{
		"\t\"context\"",
		"\t\"errors\"",
		"",
		"\t\"go.viam.com/rdk/logging\"",
		"\t\"go.viam.com/rdk/resource\"",
	}
	seenPath := map[string]bool{}
	seenName := map[string]bool{}
	for _, line := range base {
		if name, path := parseImport(line); path != "" {
			seenPath[path] = true
			seenName[name] = true
		}
	}
	var extra []string
	for _, section := range sections {
		for _, line := range strings.Split(section.Imports, "\n") {
			name, path := parseImport(line)
			if path == "" || seenPath[path] || seenName[name] {
				continue
			}
			seenPath[path] = true
			seenName[name] = true
			extra = append(extra, "\t"+strings.TrimSpace(line))
		}
	}
	sort.Strings(extra)
	return strings.Join(append(base, extra...), "\n")
}

// parseImport reads one import line into its local package name and path. The name is the explicit
// alias, or the path's last segment when there is none. A line with no quoted path yields "", "".
func parseImport(line string) (name, path string) {
	q := strings.IndexByte(line, '"')
	if q < 0 {
		return "", ""
	}
	path = strings.Trim(line[q:], `"`)
	if alias := strings.TrimSpace(line[:q]); alias != "" {
		return alias, path
	}
	segment := path
	if i := strings.LastIndexByte(segment, '/'); i >= 0 {
		segment = segment[i+1:]
	}
	return segment, path
}

func isMethodStart(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " \t"), "func ")
}

// methodBlocks splits a run of Go methods into one block each.
func methodBlocks(source string) []string {
	var blocks []string
	var cur []string
	flush := func() {
		if joined := strings.TrimSpace(strings.Join(cur, "\n")); joined != "" {
			blocks = append(blocks, joined)
		}
		cur = nil
	}
	for _, line := range strings.Split(source, "\n") {
		if isMethodStart(line) && len(cur) > 0 {
			lead := trailingDocLines(cur)
			cur = cur[:len(cur)-len(lead)]
			flush()
			cur = append(cur, lead...)
		}
		cur = append(cur, line)
	}
	flush()
	return blocks
}

// trailingDocLines is the suffix of lines that forms a doc comment directly before a following
// method: the comment lines and any blanks around them. It documents the next method, not the
// one just ended, so methodBlocks carries it onto the next block. Nil when the suffix has no comment.
func trailingDocLines(lines []string) []string {
	i := len(lines)
	hasComment := false
	for i > 0 {
		trimmed := strings.TrimSpace(lines[i-1])
		if trimmed == "" {
			i--
			continue
		}
		if strings.HasPrefix(trimmed, "//") {
			hasComment = true
			i--
			continue
		}
		break
	}
	if !hasComment {
		return nil
	}
	return lines[i:]
}

// methodName returns the name of the method a block declares, or "".
// funcLine is the method-declaring line of a block, skipping any leading doc comment.
func funcLine(block string) string {
	for _, line := range strings.Split(block, "\n") {
		if isMethodStart(line) {
			return line
		}
	}
	return ""
}

func methodName(block string) string {
	line := funcLine(block)
	closeIdx := strings.IndexByte(line, ')')
	if closeIdx < 0 {
		return ""
	}
	rest := strings.TrimSpace(line[closeIdx+1:])
	open := strings.IndexByte(rest, '(')
	if open < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:open])
}

// toPascal upper-camel-cases a subtype like "movement_sensor" to "MovementSensor".
func toPascal(value string) string {
	var b strings.Builder
	for _, part := range strings.FieldsFunc(value, func(r rune) bool {
		return r == '_' || r == '-' || r == ' '
	}) {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]))
		b.WriteString(strings.ToLower(part[1:]))
	}
	return b.String()
}
