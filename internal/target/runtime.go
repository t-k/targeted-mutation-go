package target

import (
	_ "embed"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const BytesPerSite = 40

//go:embed probe_go.txt
var probeSource string

//go:embed probe_mmap_unix.go.txt
var unixMmapProbeSource string

//go:embed probe_mmap_windows.go.txt
var windowsMmapProbeSource string

//go:embed probe_string.go.txt
var stringProbeSource string

//go:embed probe_float.go.txt
var floatProbeSource string

//go:embed probe_arith.go.txt
var arithProbeSource string

//go:embed probe_bool.go.txt
var boolProbeSource string

//go:embed probe_logic.go.txt
var logicProbeSource string

//go:embed probe_number.go.txt
var numberProbeSource string

//go:embed probe_wrap.go.txt
var wrapProbeSource string

// orderedProbeSource needs the predeclared type string.
//
//go:embed probe_ordered.go.txt
var orderedProbeSource string

// extremeProbeSource calls min and max, which need Go 1.21.
//
//go:embed probe_extreme.go.txt
var extremeProbeSource string

type Replacement struct {
	Path        string
	Line        int
	EndLine     int
	Column      int
	Expression  string
	Description string
	AddedOnly   bool
	Data        []byte
	Synthetic   bool
}

func Runtime(pkg Package) []Replacement {
	return runtimeForGOOS(pkg, runtime.GOOS)
}

func runtimeForGOOS(pkg Package, goos string) []Replacement {
	source := probeSource
	if goos == "windows" {
		source += windowsMmapProbeSource
	} else {
		source += unixMmapProbeSource
	}
	if slices.ContainsFunc(pkg.Files, func(file *File) bool {
		return slices.ContainsFunc(file.Sites, func(site *Site) bool { return site.String })
	}) {
		source += stringProbeSource
	}
	if slices.ContainsFunc(pkg.Files, func(file *File) bool {
		return slices.ContainsFunc(file.Sites, func(site *Site) bool { return site.Float })
	}) {
		source += floatProbeSource
	}
	if slices.ContainsFunc(pkg.Files, func(file *File) bool {
		return slices.ContainsFunc(file.Sites, func(site *Site) bool { return site.Arith || site.Shift || site.Assign })
	}) {
		source += arithProbeSource
	}
	if slices.ContainsFunc(pkg.Files, func(file *File) bool {
		return slices.ContainsFunc(file.Sites, func(site *Site) bool { return site.Bool })
	}) {
		source += boolProbeSource
	}
	if slices.ContainsFunc(pkg.Files, func(file *File) bool {
		return slices.ContainsFunc(file.Sites, func(site *Site) bool { return site.Logic })
	}) {
		source += logicProbeSource
	}
	if slices.ContainsFunc(pkg.Files, func(file *File) bool {
		return slices.ContainsFunc(file.Sites, func(site *Site) bool { return site.Number })
	}) {
		source += numberProbeSource
	}
	wrapped := func(name string) bool {
		return slices.ContainsFunc(pkg.Files, func(file *File) bool {
			return slices.ContainsFunc(file.Sites, func(site *Site) bool {
				return site.Wrap && strings.Contains(site.WrapBefore, name)
			})
		})
	}
	if wrapped("") {
		source += wrapProbeSource
	}
	if wrapped(probeName+"Slice(") || wrapped(probeName+"Extreme(") {
		source += orderedProbeSource
	}
	if wrapped(probeName + "Extreme(") {
		source += extremeProbeSource
	}
	source = strings.NewReplacer("PROBE_PACKAGE", pkg.Name, "PROBE", pkg.Prefix).Replace(source)
	name, _ := syntheticProbeFileName(pkg.Prefix, pkg.Paths)
	return []Replacement{{Path: filepath.Join(pkg.Dir, name), Data: []byte(source), Synthetic: true}}
}

func syntheticProbeFileName(prefix string, paths []string) (string, bool) {
	suffix := strings.ToLower(prefix) + "_probe.go"
	for _, sep := range []string{"-", "!"} {
		for count := 1; count <= 32; count++ {
			name := "0" + strings.Repeat(sep, count) + suffix
			conflict := false
			for _, p := range paths {
				base := filepath.Base(p)
				if base == "" {
					continue
				}
				if base <= name {
					conflict = true
					break
				}
			}
			if !conflict {
				return name, true
			}
		}
	}
	return "0-" + suffix, false
}
