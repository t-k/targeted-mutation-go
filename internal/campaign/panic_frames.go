package campaign

import (
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// maxStackFrames bounds the frames a baseline summary keeps per test.
const maxStackFrames = 3

var (
	stackHeader   = regexp.MustCompile(`^goroutine \d+ .*\[.+\]:$`)
	stackLocation = regexp.MustCompile(`^\t(\S.*\.(?:go|s):\d+)(?: \+0x[0-9a-f]+)?$`)
)

// stackFrames reads the goroutine dump in a test's output. A dump names the
// function and then its location; the locations outside the standard library
// tell where the user's code failed.
type stackFrames struct {
	inDump   bool
	function string
	user     []string
}

// consume reports whether line belongs to a goroutine dump, and records it if
// it is a location in the user's code.
func (s *stackFrames) consume(pkg, line string) bool {
	line = strings.TrimRight(line, "\r\n")
	if stackHeader.MatchString(line) {
		s.inDump, s.function = true, ""
		return true
	}
	if !s.inDump {
		return false
	}
	if match := stackLocation.FindStringSubmatch(line); match != nil {
		if !standardLibraryFrame(pkg, s.function, match[1]) {
			s.add(match[1])
		}
		return true
	}
	if line == "" {
		return true
	}
	if strings.HasPrefix(line, "created by ") || line[0] != ' ' && line[0] != '\t' && strings.HasSuffix(line, ")") {
		s.function = strings.TrimPrefix(line, "created by ")
		return true
	}
	s.inDump = false
	return false
}

// add keeps the innermost frames, and always the innermost one in a test file.
func (s *stackFrames) add(location string) {
	if slices.Contains(s.user, location) {
		return
	}
	if len(s.user) < maxStackFrames {
		s.user = append(s.user, location)
		return
	}
	if inTestFile(location) && !slices.ContainsFunc(s.user, inTestFile) {
		s.user[len(s.user)-1] = location
	}
}

func inTestFile(location string) bool { return strings.Contains(location, "_test.go:") }

// standardLibraryFrame reports whether the frame belongs to the Go
// distribution. Its import paths have no dot in the first element and its files
// are in <GOROOT>/src/<import path>, or in <import path> with -trimpath. The
// module of the tested package pkg may have a name without a dot as well.
func standardLibraryFrame(pkg, function, location string) bool {
	name, _, _ := strings.Cut(function, "(")
	if name == "panic" || strings.HasPrefix(location, "_testmain.go:") {
		return true
	}
	slash := strings.LastIndexByte(name, '/') + 1
	element, _, _ := strings.Cut(name[slash:], ".")
	importPath := name[:slash] + element
	first, _, _ := strings.Cut(importPath, "/")
	if own, _, _ := strings.Cut(pkg, "/"); first == "" || first == "main" || first == own || strings.Contains(first, ".") {
		return false
	}
	dir := path.Dir(filepath.ToSlash(location))
	return dir == importPath || strings.HasSuffix(dir, "/src/"+importPath)
}
