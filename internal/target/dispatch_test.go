package target

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDispatchPICT(t *testing.T) { runDispatchPICT(t, false) }
func TestDispatchRace(t *testing.T) {
	out, err := exec.Command("go", "env", "CGO_ENABLED").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(out)) == "0" {
		t.Skip("race detector requires cgo")
	}
	runDispatchPICT(t, true)
}
func runDispatchPICT(t *testing.T, race bool) {
	table, err := os.ReadFile("../../verification/pict/perf-fn-dispatch.tsv")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/dispatch\n\ngo 1.26\n")
	const src = `package main
import "runtime"
var start = named(3)
func named[T ~int](x T) (out T) {
 defer func(){out++}()
 out = func() T {return x+1}()
 return
}
func caught(p *int) { if recover()!=nil { *p++ } }
func labeled(x int) int { goto done; done: return x+1 }
func add(x,y int) int {
 _,_,line,_:=runtime.Caller(0)
 if line!=12 {panic(line)}
 return x+y
}
func main(){}
`
	write(t, dir, "fn.go", src)
	pkgs, err := Discover(context.Background(), dir, []string{"."}, "", nil, Discovery{Full: true})
	if err != nil {
		t.Fatal(err)
	}
	pkg := pkgs[0]
	f := pkg.Files[0]
	id := -1
	for i, s := range f.Sites {
		s.ID = i + 1
		if s.Arith && s.StartLine == 14 {
			id = s.ID
			if s.WantMask != (1<<2 | 1<<3 | 1<<4) {
				t.Fatalf("discovered mask %x", s.WantMask)
			}
			s.WantMask = 1 << 2
		}
	}
	generated := string(Rewrite(f, pkg.Prefix))
	if id < 1 || strings.Count(generated, pkg.Prefix+"InRange(") != 2 {
		t.Fatal(generated)
	}
	driver := `func concurrentStart() int {
 ch:=make(chan int)
 for i:=0;i<8;i++ {go func(){ch<-named(3)}()}
 for i:=0;i<8;i++ {if <-ch!=5 {panic("init")}}
 return named(3)
}
func main(){
 var n int
 func(){defer caught(&n);panic("test")}()
 if n!=1||start!=5||labeled(4)!=5 {panic("frame")}
 y,_:=strconv.Atoi(os.Args[1])
 fmt.Println(add(8,y))
}`
	generated = strings.Replace(generated, "var start = named(3)", "var start = concurrentStart()", 1)
	generated = strings.Replace(generated, "func main(){}", driver, 1)
	write(t, dir, "fn.go", strings.Replace(generated, `import "runtime"`, `import ("runtime";"os";"strconv";"fmt")`, 1))
	write(t, dir, "probe.go", string(Runtime(pkg)[0].Data))
	bin := filepath.Join(dir, "run")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	args := []string{"build", "-o", bin}
	if race {
		args = append(args, "-race")
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		if race && strings.Contains(string(out), "-race is not supported") {
			t.Skip(string(out))
		}
		t.Fatalf("%v %s\n%s", err, out, generated)
	}
	for _, row := range strings.Split(strings.TrimSpace(string(table)), "\n")[1:] {
		fields := strings.Fields(row)
		mode, inside := fields[0], fields[1] == "inside"
		y := 0
		if fields[2] == "positive" {
			y = 2
		}
		size, offset := (len(f.Sites)+1)*BytesPerSite, id*BytesPerSite
		if mode == "compact" {
			size, offset = 8, 0
		}
		trace := filepath.Join(dir, "trace")
		write(t, dir, "trace", strings.Repeat("\x00", size))
		path, selector := "", ""
		want, flags := 8+y, uint64(0)
		if mode != "disabled" {
			path = trace
		}
		if mode == "baseline" {
			flags = 1
		}
		if mode == "compact" || mode == "full" {
			target := 0
			if inside {
				target = id
				want = 8 - y
				flags = 8
				if y != 0 {
					flags = 24
				}
			}
			selector = fmt.Sprintf("%d:2:0:0", target)
		}
		cmd := exec.Command(bin, fmt.Sprint(y))
		cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "TMT_GO_TRACE="+path, "TMT_GO_MUTATION="+selector)
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != fmt.Sprintln(want) {
			t.Fatalf("%s: %v %s", row, err, out)
		}
		data, err := os.ReadFile(trace)
		if err != nil {
			t.Fatal(err)
		}
		if got := binary.NativeEndian.Uint64(data[offset:]); got != flags {
			t.Fatalf("%s: flags=%d want %d", row, got, flags)
		}
		var wantMask uint64
		if y != 0 {
			wantMask = 1 << 2
		}
		if mode == "baseline" && binary.NativeEndian.Uint64(data[offset+8:]) != wantMask {
			t.Fatalf("%s: unexpected mask %x", row, data[offset+8:offset+16])
		}
	}
}

func TestArithmeticMaskPanics(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/mask\n\ngo 1.26\n")
	pkg := Package{Name: "main", Prefix: "probe", Files: []*File{{Sites: []*Site{{Arith: true}}}}}
	write(t, dir, "probe.go", string(Runtime(pkg)[0].Data))
	write(t, dir, "main.go", `package main

func divide(op,mask uint64) (panicked bool) {
 defer func(){panicked=recover()!=nil}()
 x:=7
 probeAssign(2,op,mask,&x,0)
 return
}

func main(){
 probeStateOnce=2
 slots:=make([]uint64,15)
 probeStateValue=probeState{slots:slots,site:-1}
 if !divide(4,1<<5|1<<10)||slots[11]!=1<<10 {panic("division vs remainder and assignment")}
 slots[11]=0
 if divide(1,1<<4)||slots[11]!=1<<4 {panic("mutant division")}
 slots[11]=0
 if divide(1,0)||slots[11]!=1<<3|1<<4|1<<5|1<<10 {panic("all operations")}
 for _,c:=range []struct{op,mut,flags uint64; panics bool}{
  {4,5,8,true},{4,10,24,false},{1,4,24,true},
 } {
  probeStateValue=probeState{slots:make([]uint64,1),site:2,mask:c.mut}
  if divide(c.op,0)!=c.panics||probeStateValue.slots[0]!=c.flags {panic("replay")}
 }
}
`)
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

func TestDispatchTargetedMethod(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/method\n\ngo 1.26\n")
	write(t, dir, "method.go", `package method
type scalar int
func (x scalar) Add(y scalar) scalar {return x+y}
func shadow(x int) (r int) {r,y:=x+2,x; r+=y; return}
func closure(x int) int {return func() int {return x+1}()}
func line(x int) int {
//line generated.go:10
return x+1}
func block(x int) int { /*line generated.go:20*/ return x+1}
`)
	pkgs, err := Discover(context.Background(), dir, []string{"."}, "", nil, Discovery{Targeted: true})
	if err != nil {
		t.Fatal(err)
	}
	pkg := pkgs[0]
	f := pkg.Files[0]
	for i, s := range f.Sites {
		s.ID = 10 + i
	}
	code := string(Rewrite(f, pkg.Prefix))
	if len(f.Funcs) != 5 || !f.Funcs[2].Skip || !f.Funcs[3].Skip || !f.Funcs[4].Skip || f.Funcs[0].MinSite != 10 || f.Funcs[0].MaxSite != 10 || !f.Funcs[1].Skip ||
		strings.Count(code, pkg.Prefix+"InRange(") != 1 || !strings.Contains(code, pkg.Prefix+"Arith(10, 1, 4, x, y)") {
		t.Fatalf("spans %+v\n%s", f.Funcs, code)
	}
}
