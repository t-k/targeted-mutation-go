package target

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

func Rewrite(file *File, prefix string) []byte {
	sites := slices.Clone(file.Sites)
	slices.SortStableFunc(sites, func(a, b *Site) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		if a.End != b.End {
			return b.End - a.End
		}
		// A wrap contains the other site of the same span.
		switch {
		case a.Wrap && !b.Wrap:
			return -1
		case !a.Wrap && b.Wrap:
			return 1
		}
		return 0
	})
	var out bytes.Buffer
	previous := 0
	for i := range file.Funcs {
		fn := &file.Funcs[i]
		n := 0
		for n < len(sites) && sites[n].Start < fn.Start {
			n++
		}
		first := n
		for n < len(sites) && sites[n].End <= fn.End {
			id := sites[n].ID
			if n == first || id < fn.MinSite {
				fn.MinSite = id
			}
			if n == first || id > fn.MaxSite {
				fn.MaxSite = id
			}
			n++
		}
		if first == n || fn.Skip {
			continue
		}
		out.WriteString(rewriteSpan(file.Data, prefix, previous, fn.Start, sites[:first]))
		line := fmt.Sprintf("/*line :%d:%d*/", fn.Line, fn.Column)
		fmt.Fprintf(&out, "if !%sInRange(%d, %d) {%s", prefix, fn.MinSite, fn.MaxSite, line)
		out.Write(file.Data[fn.Start:fn.End])
		if fn.Void {
			out.WriteString("; return }; ")
		} else {
			out.WriteString("} else {")
		}
		out.WriteString(line)
		out.WriteString(rewriteSpan(file.Data, prefix, fn.Start, fn.End, sites[first:n]))
		if !fn.Void {
			out.WriteString("}")
		}
		previous = fn.End
		sites = sites[n:]
	}
	out.WriteString(rewriteSpan(file.Data, prefix, previous, len(file.Data), sites))
	return out.Bytes()
}

func rewriteSpan(data []byte, prefix string, start, end int, sites []*Site) string {
	var result bytes.Buffer
	previous := start
	for i := 0; i < len(sites); {
		site := sites[i]
		j := i + 1
		for j < len(sites) && sites[j].End <= site.End {
			j++
		}
		descendants := sites[i+1 : j]
		result.Write(data[previous:site.Start])
		if followsIdentifierByte(data, site.Start) {
			result.WriteByte(' ')
		}
		writeSite(&result, data, prefix, site, descendants)
		previous = site.End
		i = j
	}
	result.Write(data[previous:end])
	return result.String()
}

func writeSite(result *bytes.Buffer, data []byte, prefix string, site *Site, descendants []*Site) {
	if site.Wrap {
		names := strings.NewReplacer(probeName, prefix, probeSite, strconv.Itoa(site.ID))
		result.WriteString(names.Replace(site.WrapBefore))
		result.WriteString(rewriteSpan(data, prefix, site.LeftStart, site.LeftEnd, filterSpan(descendants, site.LeftStart, site.LeftEnd)))
		result.WriteString(names.Replace(site.WrapAfter))
		return
	}
	if site.Bool {
		inner := rewriteSpan(data, prefix, site.Start, site.End, descendants)
		fmt.Fprintf(result, "%sBool(%d, %s)", prefix, site.ID, inner)
		return
	}
	if site.Assign {
		leftDesc := filterSpan(descendants, site.LeftStart, site.LeftEnd)
		left := rewriteSpan(data, prefix, site.LeftStart, site.LeftEnd, leftDesc)
		if site.IncDec {
			fmt.Fprintf(result, "%sAssign(%d, %d, %d, &(%s), 1", prefix, site.ID, site.ArithOp, site.WantMask, left)
			lines := bytes.Count(data[site.Start:site.End], []byte("\n")) - bytes.Count(data[site.LeftStart:site.LeftEnd], []byte("\n"))
			if lines > 0 {
				result.WriteByte(',')
				result.WriteString(strings.Repeat("\n", lines))
			}
			result.WriteString(")")
			return
		}
		rightDesc := filterSpan(descendants, site.RightStart, site.RightEnd)
		right := rewriteSpan(data, prefix, site.RightStart, site.RightEnd, rightDesc)
		fn := "Assign"
		if site.Number {
			fn = "AssignNumber"
		}
		fmt.Fprintf(result, "%s%s(%d, %d, %d, &(%s), %s", prefix, fn, site.ID, site.ArithOp, site.WantMask, left, right)
		writeTrailingNewlines(result, data, site)
		result.WriteString(")")
		return
	}
	leftDesc := filterSpan(descendants, site.LeftStart, site.LeftEnd)
	rightDesc := filterSpan(descendants, site.RightStart, site.RightEnd)
	left := rewriteSpan(data, prefix, site.LeftStart, site.LeftEnd, leftDesc)
	right := rewriteSpan(data, prefix, site.RightStart, site.RightEnd, rightDesc)
	if site.Logic {
		// The mutants are expressed through && as well. Closures would add stack
		// frames, and recover would not work in them.
		between := string(data[site.LeftEnd:site.OperatorAt]) + "&&" + string(data[site.OperatorAt+len("&&"):site.RightStart])
		fmt.Fprintf(result, "((%[1]sLogicStart(%[2]d) || %[1]sLogicLeft(%[2]d, %[3]d, %[4]s))%[5]s(%[1]sLogicStop(%[2]d) || %[1]sLogicRight(%[2]d, %[3]d, %[6]s))) != %[1]sLogicInvert(%[2]d, %[3]d)",
			prefix, site.ID, site.ArithOp, left, between, right)
		return
	}
	if site.Arith || site.Shift {
		fn := "Arith"
		if site.Number {
			fn = "Number"
		}
		if site.Shift {
			fn = "Shift"
			if site.UntypedShift {
				right = fmt.Sprintf("%sUint(%s)", prefix, right)
			}
		}
		fmt.Fprintf(result, "%s%s(%d, %d, %d, %s, %s", prefix, fn, site.ID, site.ArithOp, site.WantMask, left, right)
		writeTrailingNewlines(result, data, site)
		result.WriteString(")")
		return
	}
	compare := "Compare"
	mask := site.Op.Mask()
	if site.String {
		compare = "CompareString"
	} else if site.Float {
		compare = "CompareFloat"
		mask = site.Op.FloatMask()
	}
	fmt.Fprintf(result, "%s%s(%d, %d, %s, %s", prefix, compare, site.ID, mask, left, right)
	writeTrailingNewlines(result, data, site)
	result.WriteString(") != 0")
}

func filterSpan(sites []*Site, start, end int) []*Site {
	if len(sites) == 0 {
		return nil
	}
	var out []*Site
	for _, s := range sites {
		if s.Start >= start && s.End <= end {
			out = append(out, s)
		}
	}
	return out
}

func writeTrailingNewlines(result *bytes.Buffer, data []byte, site *Site) {
	lines := bytes.Count(data[site.Start:site.End], []byte("\n")) -
		bytes.Count(data[site.LeftStart:site.LeftEnd], []byte("\n")) -
		bytes.Count(data[site.RightStart:site.RightEnd], []byte("\n"))
	if lines > 0 {
		result.WriteByte(',')
		result.WriteString(strings.Repeat("\n", lines))
	}
}

func followsIdentifierByte(data []byte, start int) bool {
	if start == 0 {
		return false
	}
	prev := data[start-1]
	return 'a' <= prev && prev <= 'z' || 'A' <= prev && prev <= 'Z' || '0' <= prev && prev <= '9' || prev == '_' || prev >= 0x80
}
