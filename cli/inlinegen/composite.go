// Package inlinegen assembles inline-module source from the per-API stub
// sections of an inline-module catalog. It imports only the standard library.
package inlinegen

import (
	_ "embed" // for the shell templates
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
)

// Section is one API's stub section from the catalog. Imports must include the
// API's own package. Method stubs use the ${inline_...} receiver.
type Section struct {
	API     string `json:"api"`
	Imports string `json:"imports"`
	Methods string `json:"methods"`
}

// GoCompositeMain is cmd/module/main.go for a composite. It replaces the
// catalog shell's main.go, which registers a single API.
//
//go:embed shell/main.go.tmpl
var GoCompositeMain string

//go:embed shell/module.go.tmpl
var compositeGoShell string

const (
	catalogReceiver = "${inline_module_name_camel}${inline_model_name_pascal}"
	coreType        = catalogReceiver + "Core"
	// The catalog receiver is not a Go identifier, so stubs are parsed with this in its place.
	parseReceiver = "inlineCatalogReceiver"
)

var shellImports = []string{"context", "errors", "go.viam.com/rdk/logging", "go.viam.com/rdk/resource"}

// kinematicAPIs mirrors the APIs passed to resource.RegisterKinematicAPI.
// RegisterMultiAPI panics on a model that serves more than one (RSDK-14905).
var kinematicAPIs = map[string]bool{
	"rdk:component:arm":     true,
	"rdk:component:gantry":  true,
	"rdk:component:gripper": true,
}

// AssembleGoComposite returns the module.go of one model that serves every
// section's API. Methods the APIs can share land once on a core struct. A
// method name whose signature differs between APIs goes on a per-API facade
// that embeds the core. The ${inline_*} name tokens are left for the caller.
func AssembleGoComposite(sections []Section) (string, error) {
	apis, err := parseAPIs(sections)
	if err != nil {
		return "", err
	}

	imports := newImportSet()
	stubs := make([]*stubFile, len(sections))
	for i, section := range sections {
		stubs[i], err = parseStubs(section, apis[i], imports)
		if err != nil {
			return "", fmt.Errorf("%s: %w", section.API, err)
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
				return "", fmt.Errorf("%s: %w", sections[i].API, err)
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

	return strings.NewReplacer(
		"${inline_imports}", imports.block(),
		"${inline_apis}", strings.Join(apiList, ", "),
		"${inline_core_decls}", strings.Join(coreDecls, "\n\n"),
		"${inline_facades}", strings.Join(facades, ""),
		"${inline_compose_subs}", strings.Join(composeSubs, "\n"),
	).Replace(compositeGoShell), nil
}

type api struct {
	resourceType string
	subtype      string
}

func (a api) packagePath() string {
	return "go.viam.com/rdk/" + a.resourceType + "s/" + strings.ReplaceAll(a.subtype, "_", "")
}

func parseAPIs(sections []Section) ([]api, error) {
	if len(sections) < 2 {
		return nil, fmt.Errorf("composite needs at least two APIs, got %d", len(sections))
	}
	apis := make([]api, len(sections))
	seen := map[string]bool{}
	var kinematic []string
	for i, section := range sections {
		parts := strings.Split(section.API, ":")
		if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
			return nil, fmt.Errorf("%q is not an API triplet", section.API)
		}
		if seen[section.API] {
			return nil, fmt.Errorf("%s is listed twice", section.API)
		}
		seen[section.API] = true
		if kinematicAPIs[section.API] {
			kinematic = append(kinematic, section.API)
		}
		apis[i] = api{resourceType: parts[1], subtype: parts[2]}
	}
	if len(kinematic) > 1 {
		return nil, fmt.Errorf("a model can serve only one of arm, gantry, and gripper, got %s", strings.Join(kinematic, ", "))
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
	return "inline" + name + "Facade"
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
// renamed to the composite's imports and the catalog receiver renamed to the core.
type stubFile struct {
	fset       *token.FileSet
	file       *ast.File
	apiPackage string
	// receivers maps each method declared on the catalog receiver to its
	// receiver identifier. Other declarations are helpers that stay as written.
	receivers map[*ast.FuncDecl]*ast.Ident
}

func parseStubs(section Section, a api, imports *importSet) (*stubFile, error) {
	fset := token.NewFileSet()
	importFile, err := parser.ParseFile(fset, "", "package p\nimport (\n"+section.Imports+"\n)\n", parser.ImportsOnly)
	if err != nil {
		return nil, fmt.Errorf("imports: %w", err)
	}
	file, err := parser.ParseFile(fset, "",
		"package p\n"+strings.ReplaceAll(section.Methods, catalogReceiver, parseReceiver),
		parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("methods: %w", err)
	}

	stub := &stubFile{fset: fset, file: file, receivers: map[*ast.FuncDecl]*ast.Ident{}}
	qualifiers := map[string][]*ast.Ident{}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncDecl:
			if receiver := catalogReceiverIdent(node); receiver != nil {
				stub.receivers[node] = receiver
			}
		case *ast.SelectorExpr:
			if qualifier, ok := node.X.(*ast.Ident); ok {
				qualifiers[qualifier.Name] = append(qualifiers[qualifier.Name], qualifier)
			}
		case *ast.Ident:
			if node.Name == parseReceiver {
				node.Name = coreType
			}
		}
		return true
	})

	for _, spec := range importFile.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, fmt.Errorf("imports: %w", err)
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
		return nil, fmt.Errorf("imports do not include %s", a.packagePath())
	}
	return stub, nil
}

func catalogReceiverIdent(fn *ast.FuncDecl) *ast.Ident {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return nil
	}
	receiverType := fn.Recv.List[0].Type
	if star, ok := receiverType.(*ast.StarExpr); ok {
		receiverType = star.X
	}
	if ident, ok := receiverType.(*ast.Ident); ok && ident.Name == parseReceiver {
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
