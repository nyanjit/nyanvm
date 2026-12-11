// Command sentryfork prepares a Darwin Sentry module and a NyanVM build tree.
// It runs from the NyanVM module root after the port patch has been applied.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	upstream = "gvisor.dev/gvisor"
	fork     = "github.com/nyanjit/gvisor-darwin"
	nyanvm   = "github.com/nyanjit/nyanvm"
)

type module struct {
	Path, Version, GoVersion string
}

type pkg struct {
	ImportPath, Dir string
	Module          *module
	Imports         []string
	GoFiles         []string
	SFiles          []string
	HFiles          []string
	SysoFiles       []string
	EmbedFiles      []string
	Error           *struct{ Err string }
}

func (p pkg) files() []string {
	return slices.Concat(p.GoFiles, p.SFiles, p.HFiles, p.SysoFiles, p.EmbedFiles)
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: sentryfork BUILD_DIR UPSTREAM_DIR")
		os.Exit(2)
	}
	if err := prepare(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "sentryfork:", err)
		os.Exit(1)
	}
}

func prepare(build, original string) error {
	patched, err := listPackages("-deps", "-modfile="+filepath.Join(build, "graph.mod"), "./cmd/nyanvm")
	if err != nil {
		return err
	}
	var sentryPaths []string
	for path := range patched {
		if strings.HasPrefix(path, upstream+"/") {
			sentryPaths = append(sentryPaths, path)
		}
	}
	if len(sentryPaths) == 0 {
		return errors.New("no Sentry packages in the Darwin build")
	}
	slices.Sort(sentryPaths)
	stock, err := listPackages(append([]string{"-e"}, sentryPaths...)...)
	if err != nil {
		return err
	}
	selected := make(map[string]bool)
	for _, path := range sentryPaths {
		same, err := sameSources(stock[path], patched[path])
		if err != nil {
			return err
		}
		if !same {
			selected[path] = true
		}
	}
	changed := len(selected)
	if changed == 0 {
		return errors.New("no patched packages in the Darwin build")
	}
	// An upstream importer would refer to the stock path of a forked package.
	// Also move internal packages whose upstream visibility excludes the fork.
	for previous := 0; previous != len(selected); {
		previous = len(selected)
		for _, path := range sentryPaths {
			for _, dependency := range patched[path].Imports {
				if selected[dependency] {
					selected[path] = true
				}
				if selected[path] && strings.HasPrefix(dependency, upstream+"/") &&
					strings.Contains(dependency+"/", "/internal/") {
					selected[dependency] = true
				}
			}
		}
	}

	sentryDir := filepath.Join(build, "sentry")
	appDir := filepath.Join(build, "nyanvm")
	for _, path := range slices.Sorted(maps.Keys(patched)) {
		p := patched[path]
		if p.Error != nil {
			return fmt.Errorf("%s: %s", path, p.Error.Err)
		}
		switch {
		case selected[path]:
			err = copyPackage(p, filepath.Join(sentryDir, strings.TrimPrefix(path, upstream+"/")), selected)
		case strings.HasPrefix(path, nyanvm+"/"):
			err = copyPackage(p, filepath.Join(appDir, strings.TrimPrefix(path, nyanvm+"/")), selected)
		}
		if err != nil {
			return err
		}
	}
	if err := writeSentryMod(sentryDir, patched, selected); err != nil {
		return err
	}
	for _, file := range []struct{ src, dst string }{
		{filepath.Join(original, "LICENSE"), filepath.Join(sentryDir, "LICENSE")},
		{"go.sum", filepath.Join(sentryDir, "go.sum")},
		{"go.mod", filepath.Join(appDir, "go.mod")},
		{"go.sum", filepath.Join(appDir, "go.sum")},
	} {
		data, err := os.ReadFile(file.src)
		if err != nil {
			return err
		}
		if err := os.WriteFile(file.dst, data, 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "sentryfork: %d changed packages, %d packages in fork, %d reused from upstream\n",
		changed, len(selected), len(sentryPaths)-len(selected))
	return nil
}

func listPackages(args ...string) (map[string]pkg, error) {
	cmd := exec.Command("go", append([]string{"list", "-mod=readonly",
		"-json=ImportPath,Dir,Module,Imports,GoFiles,SFiles,HFiles,SysoFiles,EmbedFiles,Error"}, args...)...)
	cmd.Env = append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0", "GOWORK=off")
	cmd.Stderr = os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	packages := make(map[string]pkg)
	decoder := json.NewDecoder(bytes.NewReader(data))
	for {
		var p pkg
		err := decoder.Decode(&p)
		if err == io.EOF {
			return packages, nil
		}
		if err != nil {
			return nil, err
		}
		packages[p.ImportPath] = p
	}
}

func sameSources(stock, patched pkg) (bool, error) {
	before, after := stock.files(), patched.files()
	slices.Sort(before)
	slices.Sort(after)
	if !slices.Equal(before, after) {
		return false, nil
	}
	for _, name := range after {
		a, err := os.ReadFile(filepath.Join(stock.Dir, name))
		if err != nil {
			return false, err
		}
		b, err := os.ReadFile(filepath.Join(patched.Dir, name))
		if err != nil {
			return false, err
		}
		if !bytes.Equal(a, b) {
			return false, nil
		}
	}
	return true, nil
}

func copyPackage(p pkg, dst string, selected map[string]bool) error {
	for _, name := range p.files() {
		src := filepath.Join(p.Dir, name)
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if filepath.Ext(name) == ".go" {
			data, err = rewriteImports(src, data, selected)
			if err != nil {
				return err
			}
		}
		file := filepath.Join(dst, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func rewriteImports(name string, source []byte, selected map[string]bool) ([]byte, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, source, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	for _, spec := range slices.Backward(file.Imports) {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, err
		}
		if selected[path] {
			start, end := fset.Position(spec.Path.Pos()).Offset, fset.Position(spec.Path.End()).Offset
			source = slices.Replace(source, start, end, []byte(strconv.Quote(fork+strings.TrimPrefix(path, upstream)))...)
		}
	}
	return source, nil
}

func writeSentryMod(dir string, graph map[string]pkg, selected map[string]bool) error {
	dependencies := make(map[string]string)
	seen := make(map[string]bool)
	var visit func(string)
	visit = func(path string) {
		if seen[path] {
			return
		}
		seen[path] = true
		p := graph[path]
		if p.Module != nil && !selected[path] {
			dependencies[p.Module.Path] = p.Module.Version
		}
		for _, imported := range p.Imports {
			visit(imported)
		}
	}
	for path := range selected {
		visit(path)
	}
	var manifest strings.Builder
	fmt.Fprintf(&manifest, "module %s\n\ngo %s\n\nrequire (\n", fork, graph[nyanvm+"/cmd/nyanvm"].Module.GoVersion)
	for _, path := range slices.Sorted(maps.Keys(dependencies)) {
		version := dependencies[path]
		if version == "" {
			return fmt.Errorf("Sentry dependency %s has no module version", path)
		}
		fmt.Fprintf(&manifest, "\t%s %s\n", path, version)
	}
	manifest.WriteString(")\n")
	return os.WriteFile(filepath.Join(dir, "go.mod"), []byte(manifest.String()), 0o644)
}
