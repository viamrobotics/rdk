package scripts

import (
	_ "embed" // for the composite templates
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"path"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"github.com/pkg/errors"

	"go.viam.com/rdk/cli/module_generate/modulegen"
)

//go:embed tmpl-composite-module
var goCompositeTmpl string

//go:embed tmpl-composite-main
var goCompositeMainTmpl string

// CompositeSection is one API's part of a composite model: its imports, which must include the
// API's own package, and its method stubs, declared on the model's struct.
// The JSON tags match an inline-module catalog's stub section.
type CompositeSection struct {
	API     string `json:"api"`
	Imports string `json:"imports"`
	Methods string `json:"methods"`
}

// A model name that is a placeholder, not a Go identifier, is parsed under this name.
const parseReceiver = "compositeModelReceiver"

var shellImports = []string{"context", "errors", "go.viam.com/rdk/logging", "go.viam.com/rdk/resource"}

// kinematicAPIs mirrors the APIs passed to resource.RegisterKinematicAPI.
// RegisterMultiAPI panics on a model that serves more than one (RSDK-14905).
var kinematicAPIs = map[string]bool{
	"rdk:component:arm":     true,
	"rdk:component:gantry":  true,
	"rdk:component:gripper": true,
}

// RenderGoComposite returns the module.go of one model that serves every section's API.
// Methods the APIs can share land once on a core struct. A method name whose signature
// differs between APIs goes on a per-API facade that embeds the core.
//
// The stubs' receiver is module.ModuleCamel + module.ModelPascal. The names in module may
// be placeholders the caller substitutes afterwards. inline adds the notice an inline
// module carries about the names the platform depends on.
func RenderGoComposite(module modulegen.ModuleInputs, sections []CompositeSection, inline bool) (string, error) {
	apis, err := parseAPIs(sections)
	if err != nil {
		return "", err
	}

	receiver := module.ModuleCamel + module.ModelPascal
	coreType := receiver + "Core"
	imports := newImportSet()
	stubs := make([]*stubFile, len(sections))
	for i, section := range sections {
		stubs[i], err = parseStubs(section, apis[i], imports, receiver, coreType)
		if err != nil {
			return "", errors.Wrap(err, section.API)
		}
	}
	colliding := collidingMethods(stubs)

	onCore := map[string]bool{"Name": true, "Close": true}
	var coreDecls, facades, composeSubs, apiList []string
	for i, stub := range stubs {
		facade := facadeTypeName(apis[i], apis)
		var facadeMethods []string
		for _, decl := range stub.file.Decls {
			fn, _ := decl.(*ast.FuncDecl)
			receiver := stub.receivers[fn]
			var dest *[]string
			switch {
			case receiver == nil:
				dest = &coreDecls
			case colliding[fn.Name.Name]:
				receiver.Name = facade
				dest = &facadeMethods
			case !onCore[fn.Name.Name]:
				onCore[fn.Name.Name] = true
				dest = &coreDecls
			default:
				continue
			}
			source, err := stub.source(decl)
			if err != nil {
				return "", errors.Wrap(err, sections[i].API)
			}
			*dest = append(*dest, source)
		}

		apiList = append(apiList, stub.apiPackage+".API")
		if len(facadeMethods) == 0 {
			composeSubs = append(composeSubs, fmt.Sprintf("\t\t%s.AsSub(core),", stub.apiPackage))
			continue
		}
		facades = append(facades, fmt.Sprintf("type %s struct {\n\t*%s\n}\n\n%s\n\n",
			facade, coreType, strings.Join(facadeMethods, "\n\n")))
		composeSubs = append(composeSubs,
			fmt.Sprintf("\t\t%s.AsSub(&%s{%s: core}),", stub.apiPackage, facade, coreType))
	}

	return renderGoTemplate(goCompositeTmpl, struct {
		Module                                                   modulegen.ModuleInputs
		Inline                                                   bool
		CoreType, Imports, APIs, CoreDecls, Facades, ComposeSubs string
	}{
		Module:      module,
		Inline:      inline,
		CoreType:    coreType,
		Imports:     imports.block(),
		APIs:        strings.Join(apiList, ", "),
		CoreDecls:   strings.Join(coreDecls, "\n\n"),
		Facades:     strings.Join(facades, ""),
		ComposeSubs: strings.Join(composeSubs, "\n"),
	})
}

// RenderGoCompositeMain returns the cmd/module/main.go of a composite model.
func RenderGoCompositeMain(module modulegen.ModuleInputs) (string, error) {
	return renderGoTemplate(goCompositeMainTmpl, module)
}

func renderGoTemplate(text string, data any) (string, error) {
	// A Windows checkout can embed the template with CRLF. Generated Go stays LF.
	tmpl, err := template.New("composite").Parse(strings.ReplaceAll(text, "\r\n", "\n"))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := tmpl.Execute(&b, data); err != nil {
		return "", err
	}
	return b.String(), nil
}

type api struct {
	resourceType string
	subtype      string
}

func (a api) packagePath() string {
	return "go.viam.com/rdk/" + a.resourceType + "s/" + strings.ReplaceAll(a.subtype, "_", "")
}

func parseAPIs(sections []CompositeSection) ([]api, error) {
	if len(sections) < 2 {
		return nil, errors.Errorf("composite needs at least two APIs, got %d", len(sections))
	}
	apis := make([]api, len(sections))
	seen := map[string]bool{}
	var kinematic []string
	for i, section := range sections {
		parts := strings.Split(section.API, ":")
		if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
			return nil, errors.Errorf("%q is not an API triplet", section.API)
		}
		if seen[section.API] {
			return nil, errors.Errorf("%s is listed twice", section.API)
		}
		seen[section.API] = true
		if kinematicAPIs[section.API] {
			kinematic = append(kinematic, section.API)
		}
		apis[i] = api{resourceType: parts[1], subtype: parts[2]}
	}
	if len(kinematic) > 1 {
		return nil, errors.Errorf("a model can serve only one of arm, gantry, and gripper, got %s", strings.Join(kinematic, ", "))
	}
	return apis, nil
}

func facadeTypeName(a api, all []api) string {
	name := toPascal(a.subtype)
	for _, other := range all {
		if other != a && other.subtype == a.subtype {
			name += toPascal(a.resourceType)
			break
		}
	}
	return strings.ToLower(name[:1]) + name[1:] + "Facade"
}

func toPascal(value string) string {
	var b strings.Builder
	for _, part := range strings.Split(value, "_") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + strings.ToLower(part[1:]))
		}
	}
	return b.String()
}

// stubFile is one section's parsed stubs, with package qualifiers already
// renamed to the composite's imports and the model's struct renamed to the core.
type stubFile struct {
	fset       *token.FileSet
	file       *ast.File
	apiPackage string
	// receivers maps each method declared on the model's struct to its
	// receiver identifier. Other declarations are helpers that stay as written.
	receivers map[*ast.FuncDecl]*ast.Ident
}

func parseStubs(section CompositeSection, a api, imports *importSet, receiver, coreType string) (*stubFile, error) {
	fset := token.NewFileSet()
	importFile, err := parser.ParseFile(fset, "", "package p\nimport (\n"+section.Imports+"\n)\n", parser.ImportsOnly)
	if err != nil {
		return nil, errors.Wrap(err, "imports")
	}
	methods := section.Methods
	if !token.IsIdentifier(receiver) {
		methods = strings.ReplaceAll(methods, receiver, parseReceiver)
		receiver = parseReceiver
	}
	file, err := parser.ParseFile(fset, "", "package p\n"+methods, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, errors.Wrap(err, "methods")
	}

	stub := &stubFile{fset: fset, file: file, receivers: map[*ast.FuncDecl]*ast.Ident{}}
	qualifiers := map[string][]*ast.Ident{}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncDecl:
			if ident := receiverIdent(node, receiver); ident != nil {
				stub.receivers[node] = ident
			}
		case *ast.SelectorExpr:
			if qualifier, ok := node.X.(*ast.Ident); ok {
				qualifiers[qualifier.Name] = append(qualifiers[qualifier.Name], qualifier)
			}
		case *ast.Ident:
			if node.Name == receiver {
				node.Name = coreType
			}
		}
		return true
	})

	for _, spec := range importFile.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, errors.Wrap(err, "imports")
		}
		name := path.Base(importPath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		isAPIPackage := importPath == a.packagePath()
		if !isAPIPackage && len(qualifiers[name]) == 0 {
			continue
		}
		compositeName := imports.add(name, importPath)
		for _, qualifier := range qualifiers[name] {
			qualifier.Name = compositeName
		}
		if isAPIPackage {
			stub.apiPackage = compositeName
		}
	}
	if stub.apiPackage == "" {
		return nil, errors.Errorf("imports do not include %s", a.packagePath())
	}
	return stub, nil
}

func receiverIdent(fn *ast.FuncDecl, receiver string) *ast.Ident {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return nil
	}
	receiverType := fn.Recv.List[0].Type
	if star, ok := receiverType.(*ast.StarExpr); ok {
		receiverType = star.X
	}
	if ident, ok := receiverType.(*ast.Ident); ok && ident.Name == receiver {
		return ident
	}
	return nil
}

func (s *stubFile) source(decl ast.Decl) (string, error) {
	var b strings.Builder
	config := printer.Config{Mode: printer.UseSpaces | printer.TabIndent, Tabwidth: 8}
	err := config.Fprint(&b, s.fset, &printer.CommentedNode{Node: decl, Comments: s.file.Comments})
	return b.String(), err
}

func collidingMethods(stubs []*stubFile) map[string]bool {
	signatures := map[string]string{}
	colliding := map[string]bool{}
	for _, stub := range stubs {
		for fn := range stub.receivers {
			signature := methodSignature(fn)
			if first, ok := signatures[fn.Name.Name]; ok && first != signature {
				colliding[fn.Name.Name] = true
			}
			signatures[fn.Name.Name] = signature
		}
	}
	return colliding
}

// methodSignature is the parameter and result types of fn. Two methods with
// equal signatures can be one method, whatever their parameter names.
func methodSignature(fn *ast.FuncDecl) string {
	var b strings.Builder
	for _, fields := range []*ast.FieldList{fn.Type.Params, fn.Type.Results} {
		b.WriteByte('(')
		if fields != nil {
			for _, field := range fields.List {
				fieldType := strings.ReplaceAll(types.ExprString(field.Type), "interface{}", "any")
				b.WriteString(strings.Repeat(fieldType+",", max(len(field.Names), 1)))
			}
		}
		b.WriteByte(')')
	}
	return b.String()
}

// importSet is the composite's imports. Each path has one name and each name one path.
type importSet struct {
	nameOf map[string]string
	taken  map[string]bool
}

func newImportSet() *importSet {
	set := &importSet{nameOf: map[string]string{}, taken: map[string]bool{}}
	for _, importPath := range shellImports {
		set.add(path.Base(importPath), importPath)
	}
	return set
}

// add records importPath and returns the name the composite uses for it:
// the name it already has, else the wanted name, else a free one.
func (s *importSet) add(name, importPath string) string {
	if existing, ok := s.nameOf[importPath]; ok {
		return existing
	}
	if s.taken[name] {
		name = path.Base(path.Dir(importPath)) + name
	}
	for base, n := name, 2; s.taken[name]; n++ {
		name = base + strconv.Itoa(n)
	}
	s.nameOf[importPath] = name
	s.taken[name] = true
	return name
}

func (s *importSet) block() string {
	var standard, external []string
	for importPath, name := range s.nameOf {
		line := "\t" + strconv.Quote(importPath)
		if name != path.Base(importPath) {
			line = "\t" + name + " " + strconv.Quote(importPath)
		}
		if strings.Contains(strings.Split(importPath, "/")[0], ".") {
			external = append(external, line)
		} else {
			standard = append(standard, line)
		}
	}
	byPath := func(lines []string) {
		sort.Slice(lines, func(i, j int) bool {
			return lines[i][strings.IndexByte(lines[i], '"'):] < lines[j][strings.IndexByte(lines[j], '"'):]
		})
	}
	byPath(standard)
	byPath(external)
	return strings.Join(append(append(standard, ""), external...), "\n")
}
