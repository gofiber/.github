// Command genapidocs updates marked Markdown blocks from Go declarations and examples.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag" //nolint:depguard // Only the standalone generator entry point parses flags.
	"fmt"
	"go/ast"
	"go/build"
	"go/doc"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"go/types"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

var (
	errOutputRequired    = errors.New("an existing Markdown output file is required")
	errNoBlocks          = errors.New("no go:doc blocks found")
	errMalformedBlocks   = errors.New("unbalanced or malformed go:doc blocks")
	errUnknownSymbol     = errors.New("unknown exported declaration or example")
	errUnplayableExample = errors.New("example cannot be rendered as a standalone program (it uses another file's declarations, or an import whose package name differs from its path and needs an explicit name)")
	errAmbiguousSymbol   = errors.New("ambiguous declaration or example name")
	errGeneratedMarker   = errors.New("generated text contains a go:doc marker")
	errUndocumentedAPI   = errors.New("exported declarations are not documented")
	errAmbiguousKey      = errors.New("literal key may be a private struct field or a map or array key; name it differently or give the literal an explicit type")
	fencePattern         = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	majorVersion         = regexp.MustCompile(`^v\d+$`)
	nearMarker           = regexp.MustCompile(`^<!--\s*/?go:doc`)
)

type packageDocs struct {
	symbols  map[string]symbolDoc
	fset     *token.FileSet
	required []string
}

type symbolDoc struct {
	node        ast.Node
	text        string
	output      string
	comments    []*ast.CommentGroup
	unordered   bool
	emptyOutput bool
	fragment    bool
}

// main regenerates the current package's marked documentation blocks.
func main() {
	output := flag.String("out", "", "existing Markdown file containing go:doc blocks")
	flag.Parse()
	if err := generate(".", *output); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// generate validates all blocks before replacing a documentation file.
func generate(dir, output string) error {
	if output == "" {
		return errOutputRequired
	}
	markdown, err := os.ReadFile(output) //nolint:gosec // The maintainer explicitly selects this existing Markdown file.
	if err != nil {
		return fmt.Errorf("read documentation: %w", err)
	}
	docs, err := loadPackage(dir)
	if err != nil {
		return err
	}
	rendered, err := render(markdown, docs)
	if err != nil {
		return err
	}
	if bytes.Equal(markdown, rendered) {
		return nil
	}
	if err := writeAtomic(output, rendered); err != nil {
		return fmt.Errorf("write documentation: %w", err)
	}
	return nil
}

// writeAtomic replaces path via a sibling temp file so an interrupted write never truncates the page.
func writeAtomic(path string, data []byte) error {
	// Write through a symlinked page so the shared target is updated instead of the link replaced.
	path, err := filepath.EvalSymlinks(path)
	var info os.FileInfo
	if err == nil {
		info, err = os.Stat(path)
	}
	if err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".genapidocs-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // Already renamed on success; best-effort cleanup otherwise.
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), info.Mode().Perm())
	}
	if err != nil {
		return fmt.Errorf("prepare temp file: %w", err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace: %w", err)
	}
	return nil
}

// loadPackage uses the Go tool's file selection under one fixed build context,
// so a page comes out the same on every machine that generates or checks it.
func loadPackage(dir string) (packageDocs, error) {
	// -find skips dependency resolution; only the package's own file lists are needed.
	cmd := exec.Command("go", "list", "-find", "-json=Dir,ImportPath,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles", ".")
	cmd.Dir = dir
	// go list only selects files, so cgo needs no C compiler here.
	// GOENV=off keeps `go env -w` values from refilling the emptied GOFLAGS and GOEXPERIMENT, which pick build tags.
	cmd.Env = append(os.Environ(), "GOENV=off", "GOFLAGS=", "GOEXPERIMENT=", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return packageDocs{}, fmt.Errorf("go list: %s: %w", stderr.String(), err)
	}
	var info build.Package
	if err = json.Unmarshal(output, &info); err != nil {
		return packageDocs{}, fmt.Errorf("decode go list: %w", err)
	}
	fset := token.NewFileSet()
	names := slices.Concat(info.GoFiles, info.CgoFiles, info.TestGoFiles, info.XTestGoFiles)
	files := make([]*ast.File, 0, len(names))
	var tests, sources []*ast.File
	// Built before go/doc filters the AST, so comments of removed unexported nodes stay unreachable.
	commentMap := ast.CommentMap{}
	for _, name := range names {
		file, parseErr := parser.ParseFile(fset, filepath.Join(info.Dir, name), nil, parser.ParseComments)
		if parseErr != nil {
			return packageDocs{}, fmt.Errorf("parse %s: %w", name, parseErr)
		}
		files = append(files, file)
		if strings.HasSuffix(name, "_test.go") {
			tests = append(tests, file)
			continue
		}
		sources = append(sources, file)
		maps.Copy(commentMap, ast.NewCommentMap(fset, file, file.Comments))
	}
	shielded, err := shieldEntryKeys(fset, sources)
	if err != nil {
		return packageDocs{}, err
	}
	examples := doc.Examples(tests...)
	pkg, err := doc.NewFromFiles(fset, files, info.ImportPath)
	if err != nil {
		return packageDocs{}, fmt.Errorf("extract package documentation: %w", err)
	}
	symbols := make(map[string]symbolDoc)
	values := slices.Concat(pkg.Consts, pkg.Vars)
	functions := slices.Clone(pkg.Funcs)
	for _, typ := range pkg.Types {
		symbols[typ.Name] = symbolDoc{node: typ.Decl, text: typ.Doc}
		values = append(values, typ.Consts...)
		values = append(values, typ.Vars...)
		functions = append(functions, typ.Funcs...)
		for _, method := range typ.Methods {
			symbols[typ.Name+"."+method.Name] = symbolDoc{node: method.Decl, text: method.Doc}
		}
	}
	for _, value := range values {
		// Value literals retain source expressions without go/doc's "filtered fields" placeholder.
		ast.Inspect(value.Decl, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok {
				lit.Incomplete = false
			}
			if pair, ok := n.(*ast.KeyValueExpr); ok {
				if key, ok := shielded[pair.Key]; ok {
					pair.Key = key
				}
			}
			return true
		})
		// Only value literals need free comments; type and func comments sit in Doc/Comment fields.
		comments := innerComments(value.Decl, commentMap)
		for _, name := range value.Names {
			symbols[name] = symbolDoc{node: value.Decl, text: value.Doc, comments: comments}
		}
	}
	for _, function := range functions {
		symbols[function.Name] = symbolDoc{node: function.Decl, text: function.Doc}
	}
	required := slices.Sorted(maps.Keys(symbols))
	for _, typ := range pkg.Types {
		// Only the declared type's own members: a constraint or a nested type's are not members of typ.
		spec, ok := typ.Decl.Specs[0].(*ast.TypeSpec)
		if !ok {
			continue
		}
		var fields []*ast.Field
		isInterface := false
		switch node := spec.Type.(type) {
		case *ast.StructType:
			fields = node.Fields.List
		case *ast.InterfaceType:
			fields, isInterface = node.Methods.List, true
		}
		for _, field := range fields {
			list := &ast.FieldList{List: []*ast.Field{field}}
			// keep the member's trailing comment inside the wrapper, so the fragment cut keeps it
			if field.Comment != nil {
				list.Closing = field.Comment.End()
			}
			var member ast.Expr = &ast.StructType{Fields: list}
			if isInterface {
				member = &ast.InterfaceType{Methods: list}
			}
			for _, name := range field.Names {
				key := typ.Name + "." + name.Name
				if _, exists := symbols[key]; !exists && ast.IsExported(name.Name) {
					symbols[key] = symbolDoc{node: member, fragment: true}
				}
			}
		}
	}
	exampleNames := make(map[string]bool)
	for _, example := range examples {
		name := "Example" + example.Name
		play := playable(fset, example)
		if previous, exists := symbols[name]; exists {
			if !exampleNames[name] || previous.node != nil && play != nil {
				return packageDocs{}, fmt.Errorf("%w: %s", errAmbiguousSymbol, name)
			}
			if play == nil {
				continue // Keep a playable example over an unplayable one with the same name.
			}
		}
		exampleNames[name] = true
		// The example's doc comment names a test function the program does not contain, so it is not published.
		symbol := symbolDoc{output: example.Output, unordered: example.Unordered, emptyOutput: example.EmptyOutput}
		if play != nil {
			symbol.node = play
		}
		symbols[name] = symbol
	}
	return packageDocs{symbols: symbols, fset: fset, required: required}, nil
}

// typeScope binds a generic type's parameters to the arguments it was instantiated with.
type typeScope map[string]boundType

// boundType is a type argument and the scope it was written in.
type boundType struct {
	typ ast.Expr
	env typeScope
}

// shieldEntryKeys wraps the unexported keys of map and array literals in parentheses and returns wrapper to key.
// go/doc drops every element keyed by an unexported identifier, but only struct fields are private;
// a map or array entry keyed by a private or predeclared constant such as true is part of the value.
func shieldEntryKeys(fset *token.FileSet, files []*ast.File) (map[ast.Expr]ast.Expr, error) {
	typeDecls := map[string]*ast.TypeSpec{}
	for _, file := range files {
		for _, decl := range file.Decls {
			if decl, ok := decl.(*ast.GenDecl); ok {
				for _, spec := range decl.Specs {
					if spec, ok := spec.(*ast.TypeSpec); ok {
						typeDecls[spec.Name.Name] = spec
					}
				}
			}
		}
	}
	// collection resolves a literal type to its map or array type, with the type arguments bound in it;
	// nil means a struct or unknown type.
	collection := func(typ ast.Expr, env typeScope) (ast.Expr, typeScope) {
		seen := map[*ast.TypeSpec]bool{} // a cyclic type declaration cannot loop forever
		for {
			var args []ast.Expr
			switch t := typ.(type) {
			case *ast.StarExpr:
				typ = t.X
				continue
			case *ast.ParenExpr:
				typ = t.X
				continue
			case *ast.IndexExpr:
				typ, args = t.X, []ast.Expr{t.Index}
			case *ast.IndexListExpr:
				typ, args = t.X, t.Indices
			case *ast.MapType, *ast.ArrayType:
				return t, env
			case *ast.SelectorExpr:
				return t, env // another package's struct cannot be keyed by this package's identifiers
			}
			name, ok := typ.(*ast.Ident)
			if !ok {
				if _, foreign := typ.(*ast.SelectorExpr); foreign && args != nil {
					return &ast.IndexListExpr{X: typ, Indices: args}, env // its elements may be this package's type arguments
				}
				if args != nil {
					continue
				}
				return nil, nil
			}
			if bound, ok := env[name.Name]; ok && args == nil {
				typ, env = bound.typ, bound.env
				continue
			}
			spec := typeDecls[name.Name]
			if spec == nil || seen[spec] {
				return nil, nil
			}
			seen[spec] = true
			inner := typeScope{}
			if spec.TypeParams != nil {
				i := 0
				for _, param := range spec.TypeParams.List {
					for _, paramName := range param.Names {
						if i < len(args) {
							inner[paramName.Name] = boundType{typ: args[i], env: env}
						}
						i++
					}
				}
			}
			typ, env = spec.Type, inner
		}
	}
	// fieldNames over-approximates the struct field names the type arguments could reach, local types included.
	fieldNames := func(args []ast.Expr, env typeScope) map[string]bool {
		names := map[string]bool{}
		seen := map[ast.Node]bool{} // a cyclic type declaration cannot loop forever
		var walk func(node ast.Node, env typeScope)
		walk = func(node ast.Node, env typeScope) {
			ast.Inspect(node, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.Field:
					for _, name := range n.Names {
						names[name.Name] = true
					}
					if len(n.Names) == 0 { // an embedded field is named after its type: T, *T, pkg.T or T[A]
						typ := n.Type
						if star, ok := typ.(*ast.StarExpr); ok {
							typ = star.X
						}
						switch t := typ.(type) {
						case *ast.IndexExpr:
							typ = t.X
						case *ast.IndexListExpr:
							typ = t.X
						}
						if sel, ok := typ.(*ast.SelectorExpr); ok {
							typ = sel.Sel
						}
						if ident, ok := typ.(*ast.Ident); ok {
							names[ident.Name] = true
						}
					}
				case *ast.Ident:
					if bound, ok := env[n.Name]; ok && !seen[bound.typ] {
						seen[bound.typ] = true
						walk(bound.typ, bound.env)
					} else if spec := typeDecls[n.Name]; spec != nil && !seen[spec] {
						seen[spec] = true
						walk(spec.Type, nil)
					}
				}
				return true
			})
		}
		for _, arg := range args {
			walk(arg, env)
		}
		return names
	}
	shielded := map[ast.Expr]ast.Expr{}
	var ambiguous error
	var visit func(lit *ast.CompositeLit, typ ast.Expr, env typeScope)
	visit = func(lit *ast.CompositeLit, typ ast.Expr, env typeScope) {
		if lit.Type != nil {
			typ, env = lit.Type, nil
		}
		typ, env = collection(typ, env)
		var keyType, elemType ast.Expr
		var fields map[string]bool
		switch t := typ.(type) {
		case *ast.MapType:
			keyType, elemType = t.Key, t.Value
		case *ast.ArrayType:
			elemType = t.Elt
		case *ast.SelectorExpr:
			keyType, elemType = t, t // another package's non-generic type nests only its own or predeclared types
		case *ast.IndexListExpr:
			// Another package's generic type nests unknown types: its hidden body may hold a map or array,
			// so a key that may be a type argument's field is ambiguous without type checking.
			keyType, elemType = t, t
			fields = fieldNames(t.Indices, env)
		}
		for _, elt := range lit.Elts {
			if pair, ok := elt.(*ast.KeyValueExpr); ok {
				// go/doc keeps exported keys either way, so only an unexported one can be wrongly dropped.
				if key, ok := pair.Key.(*ast.Ident); ok && fields[key.Name] && !ast.IsExported(key.Name) && ambiguous == nil {
					ambiguous = fmt.Errorf("%w: %s: %s", errAmbiguousKey, fset.Position(key.Pos()), key.Name)
				}
				if key, ok := pair.Key.(*ast.Ident); ok && typ != nil && !ast.IsExported(key.Name) && !fields[key.Name] {
					pair.Key = &ast.ParenExpr{Lparen: key.Pos(), X: key, Rparen: key.End()}
					shielded[pair.Key] = key
				}
				if key, ok := pair.Key.(*ast.CompositeLit); ok {
					visit(key, keyType, env)
				}
				elt = pair.Value
			}
			if value, ok := elt.(*ast.CompositeLit); ok {
				visit(value, elemType, env)
			}
		}
	}
	// Only exported package-level values are published; go/doc drops function bodies and unexported values.
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR && gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				spec, ok := spec.(*ast.ValueSpec)
				if !ok || !slices.ContainsFunc(spec.Names, (*ast.Ident).IsExported) {
					continue
				}
				for _, value := range spec.Values {
					ast.Inspect(value, func(n ast.Node) bool {
						if lit, ok := n.(*ast.CompositeLit); ok {
							visit(lit, nil, nil) // descending further is harmless: a shielded key is no longer an identifier
						}
						return true
					})
				}
			}
		}
	}
	return shielded, ambiguous
}

// innerComments returns the comments go/doc's filtered declaration still reaches, minus its doc comment.
func innerComments(decl ast.Decl, commentMap ast.CommentMap) []*ast.CommentGroup {
	var groups []*ast.CommentGroup
	ast.Inspect(decl, func(n ast.Node) bool {
		for _, group := range commentMap[n] {
			if group.Pos() >= decl.Pos() && !slices.Contains(groups, group) {
				groups = append(groups, group)
			}
		}
		return true
	})
	slices.SortFunc(groups, func(a, b *ast.CommentGroup) int { return int(a.Pos() - b.Pos()) })
	return groups
}

// playable returns the example as a standalone program, or nil when it is not one.
func playable(fset *token.FileSet, example *doc.Example) *ast.File {
	play := example.Play
	if play == nil {
		return nil
	}
	// go/doc checks single-function examples itself but trusts whole-file examples blindly.
	if file, ok := example.Code.(*ast.File); ok {
		if !selfContained(file) {
			return nil
		}
		// go/doc renames the example to main but keeps its doc comment, which names a function the program lacks.
		for index, decl := range play.Decls {
			fn, isFunc := decl.(*ast.FuncDecl)
			if !isFunc || fn.Recv != nil || fn.Name.Name != "main" || fn.Doc == nil {
				continue
			}
			play.Comments = slices.DeleteFunc(slices.Clone(play.Comments), func(group *ast.CommentGroup) bool { return group == fn.Doc })
			renamed := *fn
			renamed.Doc = nil
			play.Decls = slices.Clone(play.Decls)
			play.Decls[index] = &renamed
		}
	}
	play.Decls = slices.DeleteFunc(slices.Clone(play.Decls), func(decl ast.Decl) bool {
		gen, ok := decl.(*ast.GenDecl)
		return ok && gen.Tok == token.IMPORT && len(gen.Specs) == 0
	})
	// go/doc skips composite literal keys when it collects imports and declarations,
	// so a key such as http.MethodGet can leave the program it built without its import.
	var src bytes.Buffer
	if err := printer.Fprint(&src, fset, play); err != nil {
		return nil
	}
	if built, err := parser.ParseFile(token.NewFileSet(), "", src.Bytes(), 0); err != nil || !selfContained(built) {
		return nil
	}
	return play
}

// selfContained reports whether every identifier the file leaves unresolved is a builtin or an import.
func selfContained(file *ast.File) bool {
	unresolved := make(map[*ast.Ident]bool, len(file.Unresolved))
	for _, ident := range file.Unresolved {
		unresolved[ident] = types.Universe.Lookup(ident.Name) == nil
	}
	imports := map[string]bool{}
	dot := false
	for _, spec := range file.Imports {
		importPath := strings.Trim(spec.Path.Value, "\"`") // The parser already rejected malformed paths.
		// shortcut: like go/doc, assume an unrenamed import's name is its last non-version path element; validate by compiling if a package breaks that.
		name := filepath.Base(importPath)
		if dir := filepath.Dir(importPath); majorVersion.MatchString(name) && dir != "." {
			name = filepath.Base(dir)
		}
		// Since Go 1.26, go/doc drops a "go-" prefix and cuts at the first non-identifier rune (go-redis -> redis, sentry-go -> sentry).
		name = strings.TrimPrefix(name, "go-")
		if end := strings.IndexFunc(name, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }); end >= 0 {
			name = name[:end]
		}
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "." {
			dot = true // A dot import can only supply exported names, so lowercase ones stay unresolved.
			continue
		}
		imports[name] = true
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if ident, ok := sel.X.(*ast.Ident); ok && imports[ident.Name] {
				delete(unresolved, ident)
			}
		}
		// The parser never reports composite literal keys as unresolved (go.dev/issue/45160),
		// so a map, slice or array key naming another file's declaration has to be found here.
		// shortcut: only literals that spell out their type are checked; compile the program if named or elided types hide one.
		if lit, ok := n.(*ast.CompositeLit); ok && keyed(lit.Type) {
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if ident, ok := kv.Key.(*ast.Ident); ok && ident.Obj == nil && file.Scope.Lookup(ident.Name) == nil && types.Universe.Lookup(ident.Name) == nil {
					unresolved[ident] = true
				}
			}
		}
		return true
	})
	for ident, foreign := range unresolved {
		if foreign && (!dot || !ident.IsExported()) {
			return false
		}
	}
	return true
}

// keyed reports whether a composite literal of this type takes values, not field names, as keys.
func keyed(typ ast.Expr) bool {
	switch typ.(type) {
	case *ast.MapType, *ast.ArrayType:
		return true
	default:
		return false
	}
}

// codeIndented reports whether a line opens with CommonMark's four columns of indentation, counting tab stops.
func codeIndented(line string) bool {
	column := 0
	for _, r := range line {
		switch r {
		case ' ':
			column++
		case '\t':
			column += 4 - column%4
		default:
			return false
		}
		if column >= 4 {
			return true
		}
	}
	return false
}

// render replaces whole-line markers outside code fences and preserves the file's line endings.
func render(markdown []byte, docs packageDocs) ([]byte, error) {
	newline := "\n"
	if first := bytes.IndexByte(markdown, '\n'); first > 0 && markdown[first-1] == '\r' {
		newline = "\r\n"
	}
	var result bytes.Buffer
	var names []string
	var fence string
	blocks := 0
	checkAll := false
	selected := map[ast.Node]bool{}
	for index, line := range strings.SplitAfter(string(markdown), "\n") {
		content := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		// A block's old body is regenerated, so a damaged fence inside it must not hide the closing marker.
		if names == nil {
			match := fencePattern.FindStringSubmatch(content)
			if match != nil && fence == "" && match[1][0] == '`' && strings.Contains(match[2], "`") {
				match = nil // CommonMark: a backtick fence's info string cannot contain a backtick.
			}
			if match != nil {
				if fence == "" {
					fence = match[1]
				} else if match[1][0] == fence[0] && len(match[1]) >= len(fence) && strings.TrimSpace(match[2]) == "" {
					fence = ""
				}
			}
			if fence != "" || match != nil {
				fmt.Fprint(&result, line)
				continue
			}
			if codeIndented(content) {
				// An indented marker may sit in a list item, where CommonMark does not read it as code.
				if nearMarker.MatchString(strings.TrimSpace(content)) {
					return nil, fmt.Errorf("%w: indented marker at line %d", errMalformedBlocks, index+1)
				}
				fmt.Fprint(&result, line)
				continue
			}
		}
		content = strings.TrimSpace(content)
		if rest, opener := strings.CutPrefix(content, "<!-- go:doc "); opener && strings.HasSuffix(rest, " -->") {
			if names != nil {
				return nil, fmt.Errorf("%w at line %d", errMalformedBlocks, index+1)
			}
			names = strings.Fields(strings.TrimSuffix(rest, " -->"))
			if len(names) == 0 {
				return nil, fmt.Errorf("%w at line %d", errMalformedBlocks, index+1)
			}
			fmt.Fprint(&result, line)
			continue
		}
		if content == "<!-- /go:doc -->" {
			if names == nil {
				return nil, fmt.Errorf("%w at line %d", errMalformedBlocks, index+1)
			}
			body, err := renderSymbols(names, docs, selected)
			if err != nil {
				return nil, err
			}
			result.Write(bytes.ReplaceAll(body, []byte("\n"), []byte(newline)))
			fmt.Fprint(&result, newline, line)
			names = nil
			blocks++
			continue
		}
		if names != nil {
			continue
		}
		if content == "<!-- go:doc-all -->" {
			checkAll = true
		} else if nearMarker.MatchString(content) {
			// A misspelled marker would otherwise read as prose and leave its block stale.
			return nil, fmt.Errorf("%w at line %d", errMalformedBlocks, index+1)
		}
		fmt.Fprint(&result, line)
	}
	if names != nil {
		return nil, fmt.Errorf("%w: missing closing marker", errMalformedBlocks)
	}
	if fence != "" {
		// An open fence would silently hide every marker below it.
		return nil, fmt.Errorf("%w: unclosed code fence", errMalformedBlocks)
	}
	if blocks == 0 {
		return nil, errNoBlocks
	}
	if checkAll {
		var missing []string
		for _, name := range docs.required {
			if !selected[docs.symbols[name].node] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("%w: %s", errUndocumentedAPI, strings.Join(missing, ", "))
		}
	}
	return result.Bytes(), nil
}

// renderSymbols prints declarations once per block and rejects marker text in generated content.
func renderSymbols(names []string, docs packageDocs, selected map[ast.Node]bool) ([]byte, error) {
	var code bytes.Buffer
	seen := map[ast.Node]bool{}
	for _, name := range names {
		symbol, ok := docs.symbols[name]
		if !ok {
			return nil, fmt.Errorf("%w: %s", errUnknownSymbol, name)
		}
		if symbol.node == nil {
			return nil, fmt.Errorf("%w: %s", errUnplayableExample, name)
		}
		if seen[symbol.node] {
			continue
		}
		seen[symbol.node] = true
		selected[symbol.node] = true
		var formatted bytes.Buffer
		// Indent with spaces for markdownlint; the printer escapes literals, so their tabs survive.
		config := printer.Config{Mode: printer.UseSpaces, Tabwidth: 4}
		var node any = symbol.node
		if symbol.comments != nil {
			node = &printer.CommentedNode{Node: symbol.node, Comments: symbol.comments}
		}
		if err := config.Fprint(&formatted, docs.fset, node); err != nil {
			return nil, fmt.Errorf("format %s: %w", name, err)
		}
		printed := bytes.TrimRight(formatted.Bytes(), "\n")
		if symbol.fragment {
			// Drop the wrapper's braces and one indent level from every line, not only the first.
			printed = printed[bytes.IndexByte(printed, '{')+1 : bytes.LastIndexByte(printed, '}')]
			printed = bytes.TrimSpace(dedent(printed))
		}
		goFence := codeFence(append([]byte(symbol.text), printed...))
		fmt.Fprintln(&code)
		fmt.Fprint(&code, goFence, "go\n")
		if text := strings.TrimSpace(symbol.text); text != "" {
			for line := range strings.SplitSeq(text, "\n") {
				// Doc text is prose, so its tabs are only gofmt code-block indentation.
				fmt.Fprint(&code, strings.TrimRight("// "+strings.ReplaceAll(line, "\t", "    "), " ")+"\n")
			}
		}
		code.Write(printed)
		fmt.Fprint(&code, "\n", goFence, "\n")
		if symbol.output != "" || symbol.emptyOutput {
			label := "Output:"
			if symbol.unordered {
				label = "Unordered output:"
			}
			outFence := codeFence([]byte(symbol.output))
			fmt.Fprint(&code, "\n", label, "\n\n", outFence, "text\n", symbol.output, outFence, "\n")
		}
	}
	if bytes.Contains(code.Bytes(), []byte("<!-- go:doc")) || bytes.Contains(code.Bytes(), []byte("<!-- /go:doc")) {
		return nil, errGeneratedMarker
	}
	return code.Bytes(), nil
}

// dedent drops one indent level from each printed line, except lines inside a raw string, which print verbatim.
func dedent(src []byte) []byte {
	file := token.NewFileSet().AddFile("", -1, len(src))
	var scan scanner.Scanner
	scan.Init(file, src, nil, scanner.ScanComments)
	var raw [][2]int
	for {
		pos, tok, lit := scan.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.STRING && lit[0] == '`' {
			raw = append(raw, [2]int{file.Offset(pos), file.Offset(pos) + len(lit)})
		}
	}
	var out bytes.Buffer
	offset := 0
	for line := range bytes.Lines(src) {
		start := offset
		offset += len(line)
		if !slices.ContainsFunc(raw, func(r [2]int) bool { return r[0] < start && start < r[1] }) {
			line = bytes.TrimPrefix(line, []byte("    "))
		}
		out.Write(line)
	}
	return out.Bytes()
}

// codeFence returns a backtick fence longer than any backtick run in content, so content cannot close it.
func codeFence(content []byte) string {
	longest, run := 2, 0
	for _, c := range content {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", longest+1)
}
