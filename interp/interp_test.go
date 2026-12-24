// Tests for GoAWK interpreter.
package interp_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/benhoyt/goawk/interp"
	"github.com/benhoyt/goawk/parser"
)

var (
	awkExe string
)

func TestMain(m *testing.M) {
	flag.StringVar(&awkExe, "awk", "gawk", "awk executable name")
	flag.Parse()
	os.Exit(m.Run())
}

type interpTest struct {
	src    string // if this includes "!awk" or "!gawk" those interpreters won't be run
	in     string
	out    string
	err    string // error from GoAWK must equal this
	awkErr string // error from awk/gawk must contain this
}

// Note: a lot of these are really parser tests too.
var interpTests = []interpTest{
	// BEGIN and END work correctly
	{`BEGIN { print "b" }`, "", "b\n", "", ""},
	{`BEGIN { print "b" }`, "foo", "b\n", "", ""},
	{`END { print "e" }`, "", "e\n", "", ""},
	{`END { print "e" }`, "foo", "e\n", "", ""},
	{`BEGIN { print "b"} END { print "e" }`, "", "b\ne\n", "", ""},
	{`BEGIN { print "b"} END { print "e" }`, "foo", "b\ne\n", "", ""},
	{`BEGIN { print "b"} $0 { print NR } END { print "e" }`, "foo", "b\n1\ne\n", "", ""},
	{`BEGIN { printf "x" }; BEGIN { printf "y" }`, "", "xy", "", ""},

	// Presence of patterns and actions
	{``, "foo", "", "", ""},                    // no pattern, no action
	{`0`, "foo", "", "", ""},                   // false pattern, no action
	{`1`, "foo", "foo\n", "", ""},              // true pattern, no action
	{`{}`, "foo", "", "", ""},                  // no pattern, empty action (issue #228)
	{`0 {}`, "foo", "", "", ""},                // false pattern, empty action
	{`1 {}`, "foo", "", "", ""},                // true pattern, empty action (issue #261)
	{`{ print $1 }`, "foo", "foo\n", "", ""},   // no pattern, non-empty action
	{`0 { print $1 }`, "foo", "", "", ""},      // false pattern, non-empty action
	{`1 { print $1 }`, "foo", "foo\n", "", ""}, // true pattern, non-empty action

	// Patterns
	{`$0`, "foo\n\nbar", "foo\nbar\n", "", ""},
	{`{ print $0 }`, "foo\n\nbar", "foo\n\nbar\n", "", ""},
	{`$1=="foo"`, "foo\n\nbar", "foo\n", "", ""},
	{`$1==42`, "foo\n42\nbar", "42\n", "", ""},
	{`$1=="42"`, "foo\n42\nbar", "42\n", "", ""},
	{`/foo/`, "foo\nx\nfood\nxfooz\nbar", "foo\nfood\nxfooz\n", "", ""},
	{`/foo/ { print NR }  /foo/`, "foo\nx\nfood\n", "1\nfoo\n3\nfood\n", "", ""},
	{`NR==2, NR==4`, "1\n2\n3\n4\n5\n6\n", "2\n3\n4\n", "", ""},
	{`
NR==2, NR==4 { print $0 }
NR==3, NR==5 { print NR }
`, "a\nb\nc\nd\ne\nf\ng", "b\nc\n3\nd\n4\n5\n", "", ""},

	// field separator cannot match empty field
	{`BEGIN {FS = "[^,]*"} {for (i=1;i<=NF;i++) print i, "<"$i">"}`, `x,,z`, "1 <>\n2 <,,>\n3 <>\n", "", ""},
	{`BEGIN {FS = "[^a-z]*"} {for (i=1;i<=NF;i++) print i, "<"$i">"}`, `xyz`, "1 <xyz>\n", "", ""},
	{`BEGIN {FS = "[0-9]*"} {for (i=1;i<=NF;i++) print i, "<"$i">"}`, `xyz`, "1 <xyz>\n", "", ""},
	{`BEGIN {FS = "(abc)?"} {for (i=1;i<=NF;i++) print i, "<"$i">"}`, `abcdef`, "1 <>\n2 <def>\n", "", ""},

	// print and printf statements
	{`BEGIN { print "x", "y" }`, "", "x y\n", "", ""},
	{`BEGIN { print OFS; OFS = ","; print "x", "y" }`, "", " \nx,y\n", "", ""},
	{`BEGIN { print ORS; ORS = "."; print "x", "y" }`, "", "\n\nx y.", "", ""},
	{`BEGIN { print ORS; ORS = ""; print "x", "y" }`, "", "\n\nx y", "", ""},
	{`{ print; print }`, "foo", "foo\nfoo\n", "", ""},
	{`BEGIN { print; print }`, "", "\n\n", "", ""},
	{`BEGIN { printf "%% %d %x %c %f %s", 42, 42, 42, 42, 42 }`, "", "% 42 2a * 42.000000 42", "", ""},
	{`BEGIN { printf "%3d", 42 }`, "", " 42", "", ""},
	{`BEGIN { printf "%3s", "x" }`, "", "  x", "", ""},
	// Without -c, %s width and precision count bytes, not characters (gawk does the same under LC_ALL=C).
	{`BEGIN { printf "%3s:%.1s", "╋", "╋" }  # !awk !gawk`, "", "╋:\xe2", "", ""},
	{`BEGIN { printf "[%-4s]", "╋" }  # !awk !gawk`, "", "[╋ ]", "", ""},
	{`BEGIN { printf "[%*.*s]", 4, 1, "╋" }  # !awk !gawk`, "", "[   \xe2]", "", ""}, // dynamic width and precision too
	// Byte-counted width; like C, the '0' flag doesn't apply to %s
	{`BEGIN { printf "[%06s][%-06s]", "╋", "╋" }  # !awk !gawk`, "", "[   ╋][╋   ]", "", ""},
	{`BEGIN { printf "%.1g", 42 }  # !windows-gawk`, "", "4e+01", "", ""}, // for some reason gawk gives "4e+001" on Windows
	{`BEGIN { printf "%g", 12345.678 }`, "", "12345.7", "", ""},           // bare %g defaults to 6 significant digits (like C/awk)
	{`BEGIN { printf "%G", 12345.678 }`, "", "12345.7", "", ""},
	{`BEGIN { printf "%g", 0.666666666666 }`, "", "0.666667", "", ""},
	{`BEGIN { printf "%g %g", 3.14159265358979, 100000 }`, "", "3.14159 100000", "", ""},
	{`BEGIN { printf "%d", 12, 34 }`, "", "12", "", ""},
	{`BEGIN { printf "%d" }`, "", "", "format error: got 0 args, expected 1", "not enough arg"},
	// Our %c handling is mostly like awk's, except for multiples
	// 256, where awk is weird, and we're like mawk
	{`BEGIN { printf "%c", 0 }`, "", "\x00", "", ""},
	{`BEGIN { printf "%c", 127 }`, "", "\x7f", "", ""},
	{`BEGIN { printf "%c", 128 }  # !gawk`, "", "\x80", "", ""},
	{`BEGIN { printf "%c", 255 }  # !gawk`, "", "\xff", "", ""},
	{`BEGIN { printf "%c", 256 }  # !gawk`, "", "\x00", "", ""},
	{`BEGIN { printf "%c", "xyz" }`, "", "x", "", ""},
	{`BEGIN { printf "%c", "" }  # !awk`, "", "\x00", "", ""},
	{`BEGIN { printf }  # !awk !posix - doesn't error on this`, "", "", "parse error at 1:16: expected printf args, got none", "printf: no arguments"},
	{`BEGIN { printf("%%%dd", 4) }`, "", "%4d", "", ""},
	{`BEGIN { printf "%d %i %o %u %x %X", 42, 42, 42, 42, 42, 42 }`, "", "42 42 52 42 2a 2A", "", ""},
	{`BEGIN { printf "%d %i %o %u %x %X", -42, -42, -42, -42, -42, -42 }`, "", "-42 -42 1777777777777777777726 18446744073709551574 ffffffffffffffd6 FFFFFFFFFFFFFFD6", "", ""},
	{`BEGIN { printf "%u %x %o", 1e19, 1e19, 1e19 }  # !awk`, "", "10000000000000000000 8ac7230489e80000 1053071060221172000000", "", ""},
	{`BEGIN { printf "%d %i %d", 1e19, -1e19, 1e30 }  # !awk`, "", "10000000000000000000 -10000000000000000000 1000000000000000019884624838656", "", ""},
	{`BEGIN { printf "[%25d][%-22u]", 1e19, 1e19 }  # !awk`, "", "[     10000000000000000000][10000000000000000000  ]", "", ""},
	// Gawk switches to %g for hex and octal values outside the uint64 range
	{`BEGIN { printf "[%x][%X][%#o][%#x][%x][%25x]", 2^63, 2^64, 2^63, 1e30, -1e19, 2^64 }  # !awk !gawk`, "",
		"[8000000000000000][10000000000000000][01000000000000000000000][0xc9f2c9cd04675000000000000][-8ac7230489e80000][        10000000000000000]", "", ""},
	// The output of %a is normalised differently on Gawk under Windows (as 0x9.a51eb851eb85p+7), so skip there.
	{`BEGIN { printf "%a %A\n", 1234.56, 1234.56 }  # !windows-gawk`, "", "0x1.34a3d70a3d70ap+10 0X1.34A3D70A3D70AP+10\n", "", ""},
	{`BEGIN { printf "[%a][%a][%A][%#.0a][%010a][%+a]", 1, -1.5, 255, 1, 1.5, 0 }  # !windows-gawk`, "", "[0x1p+0][-0x1.8p+0][0X1.FEP+7][0x1.p+0][0x001.8p+0][+0x0p+0]", "", ""},
	// Infinity and NaN are formatted like C's printf ("inf", "nan"), not like Go's fmt ("+Inf", "NaN").
	{`BEGIN { inf = 2^1024; printf "%f %e %g %.2f %a|%6f|%-6f|", inf, inf, inf, -inf, inf, inf, inf }  # !gawk - newer Gawk prints "+inf"`, "", "inf inf inf -inf inf|   inf|inf   |", "", ""},
	{`BEGIN { inf = 2^1024; printf "%E %G %A %+f|% f|%06f|", inf, -inf, inf, inf, inf, -inf }  # !gawk`, "", "INF -INF INF +inf| inf|  -inf|", "", ""},
	{`BEGIN { x = sprintf("%f", 2^1024); print x, length(x) }  # !gawk`, "", "inf 3\n", "", ""},
	{`BEGIN { nan = log(-1); printf "%f %e %g %E %G|%5f|", nan, nan, nan, nan, nan, nan }  # !awk !gawk !posix - sign of NaN varies`, "", "nan nan nan NAN NAN|  nan|", "", ""},
	{`BEGIN { inf = 2^1024; printf "%d %i %u %x %X %o %d|%5d|%-5d|%+d|", inf, inf, inf, inf, inf, inf, -inf, inf, inf, inf }  # !gawk`, "",
		"inf inf inf inf INF inf -inf|  inf|inf  |+inf|", "", ""},
	{`BEGIN { nan = log(-1); printf "%d %u %X|%5d|", nan, nan, nan, nan }  # !awk !gawk !posix - sign of NaN varies`, "",
		"nan nan NAN|  nan|", "", ""},
	// Flags and precision with integer conversions, as in C
	{`BEGIN { printf "[%.0d][%5.0d][%+.d][% .d][%.0x][%#.0o][%#x][%#o]", 0, 0, 0, 0, 0, 0, 0, 0 }`, "", "[][     ][+][ ][][0][0][0]", "", ""},
	{`BEGIN { printf "[%.3d][%08.3d][%-8.3d][%+.3d][%#.3x][%#05x][%#.3o]", -5, 5, 5, 5, 255, 255, 1 }`, "", "[-005][     005][005     ][+005][0x0ff][0x0ff][001]", "", ""},
	{`BEGIN { printf "[%+u][% x][%+o][%+ d][%-05d][%00005d]", 5, 5, 5, 3, 5, 6 }`, "", "[5][5][5][+3][5    ][00006]", "", ""},
	{`BEGIN { printf "[%i][%d][%d][%x][%.20d]", 3.99, -3.99, -0.5, 23.7, 1 }`, "", "[3][-3][0][17][00000000000000000001]", "", ""},
	// Alternate form and rounding with floating-point conversions
	{`BEGIN { printf "[%#.0f][%#.0e][%#g][%#.3g][%#.0g][%.0g]", 2.5, 2.5, 2.5, 100, 0.5, 0.5 }  # !windows-gawk - Gawk on Windows gives 3-digit exponents`, "", "[2.][2.e+00][2.50000][100.][0.5][0.5]", "", ""},
	{`BEGIN { printf "[%g][%g][%g][%g][%G]", 1e-4, 1e-5, 123456, 1234567, 1e-10 }  # !windows-gawk`, "", "[0.0001][1e-05][123456][1.23457e+06][1E-10]", "", ""},
	{`BEGIN { printf "[%.20f][%.17g][%f]", 0.1, 0.1, 1e22 }`, "", "[0.10000000000000000555][0.10000000000000001][10000000000000000000000.000000]", "", ""},
	{`BEGIN { printf "[%010.3f][%-010.3f|][%+010.3f][% 010.3f]", -3.14159, 3.14159, 3.14159, 3.14159 }`, "", "[-00003.142][3.142     |][+00003.142][ 00003.142]", "", ""},
	{`BEGIN { printf "[%f][%e][%g][%d]", -0.0, -0.0, -0.0, -0.0 }  # !windows-gawk - Gawk on Windows gives 3-digit exponents`, "", "[-0.000000][-0.000000e+00][-0][0]", "", ""},
	{`BEGIN { printf "[%F][%5.1F]", 1.25, 2.25 }`, "", "[1.250000][  2.2]", "", ""},
	{`BEGIN { printf "%F %F", -log(0), log(-1) }  # !awk !gawk !posix - gawk prints "+INF", sign of NaN varies`, "", "INF NAN", "", ""},
	// Glibc (and so Gawk) has a bug here: it drops the trailing zeros when rounding increases the exponent.
	{`BEGIN { printf "%#g", 999999.5 }  # !gawk`, "", "1.00000e+06", "", ""},
	// %c and %s don't use the precision (for %c) or the '0' flag
	{`BEGIN { printf "[%.0c][%3c][%-3c][%05c][%05s]", "x", 66, "x", "y", "ab" }`, "", "[x][  B][x  ][    y][   ab]", "", ""},
	{`BEGIN { printf "%c%c%c%c", 4294967295, -1, 256+65, 1e30 }  # !gawk - Gawk uses UTF-8 here`, "", "\xff\xffA\x00", "", ""},
	// Like Gawk, allow C's length modifiers (and the "'" flag), and ignore flags and width for "%%"
	{`BEGIN { printf "[%5%][%ld][%lf][%hd]", 5, 1.5, 3 }  # !posix`, "", "[%][5][1.500000][3]", "", ""},
	{`BEGIN { printf "[%'d]", 1234567 }  # !posix !darwin-gawk !windows-gawk - Gawk's locale on macOS and Windows groups thousands`, "", "[1234567]", "", ""},
	{`BEGIN { printf "%5" }  # !awk !gawk - Gawk prints it literally`, "", "", "format error: expected type specifier after %", ""},
	{`BEGIN { printf "%z" }  # !awk !gawk`, "", "", "format error: invalid format type 'z'", ""},
	{`BEGIN { printf "%5l" }  # !awk !gawk`, "", "", "format error: invalid format type 'l'", ""},
	{`BEGIN { printf "%lq" }  # !awk !gawk`, "", "", "format error: invalid format type 'q'", ""},
	// Like Go's fmt, a width or precision above 1e6 is an error (C and Gawk try to print it)
	{`BEGIN { printf "%1000001d", 1 }  # !awk !gawk`, "", "", "format error: width or precision too large", ""},
	{`BEGIN { printf "%.1000001s", "x" }  # !awk !gawk`, "", "", "format error: width or precision too large", ""},
	{`BEGIN { printf "%*d", 1000001, 1 }  # !awk !gawk`, "", "", "format error: width or precision too large", ""},
	{`BEGIN { printf "%*d", -1e19, 1 }  # !awk !gawk`, "", "", "format error: width or precision too large", ""},
	{`BEGIN { printf "%.*s", 1e19, "x" }  # !awk !gawk`, "", "", "format error: width or precision too large", ""},
	{`BEGIN { printf "%*d", -log(0), 1 }  # !awk !gawk`, "", "", "format error: width or precision too large", ""},
	{`BEGIN { printf "%.*f", -log(0), 1 }  # !awk !gawk`, "", "", "format error: width or precision too large", ""},
	{`BEGIN { printf "[%*d][%.*s]", 1000000.9, 1, 1000000, "x" }`, "", "[" + strings.Repeat(" ", 999999) + "1][x]", "", ""},

	// if and loop statements
	{`BEGIN { if (1) print "t"; }`, "", "t\n", "", ""},
	{`BEGIN { if (0) print "t"; }`, "", "", "", ""},
	{`BEGIN { if (1) print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if (0) print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if (1==1) print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if (1==2) print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if (1!=1) print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if (1!=2) print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if (1>2) print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if (2>1) print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if (1>2) print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if (2>1) print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if (1>=2) print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if (2>=1) print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if (1<2) print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if (2<1) print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if (1<=2) print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if (2<=1) print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if ("a"=="a") print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if ("a"=="b") print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if ("a"!="a") print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if ("a"!="b") print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if ("a">"b") print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if ("b">"a") print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if ("a">"b") print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if ("b">"a") print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if ("a">="b") print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if ("b">="a") print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if ("a"<"b") print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if ("b"<"a") print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { if ("a"<="b") print "t"; else print "f" }`, "", "t\n", "", ""},
	{`BEGIN { if ("b"<="a") print "t"; else print "f" }`, "", "f\n", "", ""},
	{`BEGIN { for (;;) { print "x"; break } }`, "", "x\n", "", ""},
	{`BEGIN { for (;;) { printf "%d ", i; i++; if (i>2) break; } }`, "", "0 1 2 ", "", ""},
	{`BEGIN { for (i=5; ; ) { printf "%d ", i; i++; if (i>8) break; } }`, "", "5 6 7 8 ", "", ""},
	{`BEGIN { for (i=5; ; i++) { printf "%d ", i; if (i>8) break; } }`, "", "5 6 7 8 9 ", "", ""},
	{`BEGIN { for (i=5; i<8; i++) { printf "%d ", i } }`, "", "5 6 7 ", "", ""},
	{`BEGIN { for (i=3; i>0; i--) { printf "%d ", i } }`, "", "3 2 1 ", "", ""},
	{`BEGIN { for (i=3; i>=0; i--) { printf "%d ", i } }`, "", "3 2 1 0 ", "", ""},
	{`BEGIN { for (i=0; i<10; i++) { if (i < 5) continue; printf "%d ", i } }`, "", "5 6 7 8 9 ", "", ""},
	{`BEGIN { for (i=0; i<100; i++) s+=i; print s }`, "", "4950\n", "", ""},
	{`BEGIN { a[1]=1; a[2]=1; for (k in a) { s++; break } print s }`, "", "1\n", "", ""},
	{`BEGIN { a[1]=1; a[2]=1; a[3]=1; for (k in a) { if (k==2) continue; s++ } print s }`, "", "2\n", "", ""},
	{`function alen(a, k, n) { n=0; for (k in a) n++; return n }  BEGIN { a[1]=1; a[2]=1; print alen(a) }`, "", "2\n", "", ""},
	{`BEGIN { a["x"]=1; for (SUBSEP in a) print SUBSEP, a[SUBSEP] }`, "", "x 1\n", "", ""},
	{`BEGIN { a["x"]=1; for (NR in a) print NR, a[NR] }`, "", "x 1\n", "", ""},
	{`BEGIN { while (i<3) { i++; s++; break } print s }`, "", "1\n", "", ""},
	{`BEGIN { while (i<3) { i++; if (i==2) continue; s++ } print s }`, "", "2\n", "", ""},
	{`BEGIN { do { i++; s++; break } while (i<3); print s }`, "", "1\n", "", ""},
	{`BEGIN { do { i++; if (i==2) continue; s++ } while (i<3); print s }`, "", "2\n", "", ""},
	{`BEGIN { a["x"] = 3; a["y"] = 4; for (k in a) x += a[k]; print x }`, "", "7\n", "", ""},
	{`BEGIN { while (i < 5) { print i; i++ } }`, "", "\n1\n2\n3\n4\n", "", ""},
	{`BEGIN { do { print i; i++ } while (i < 5) }`, "", "\n1\n2\n3\n4\n", "", ""},
	{`BEGIN { for (i=0; i<10; i++); printf "x" }`, "", "x", "", ""},
	{`BEGIN { s="x"; while (s=="x") { print s; s="y" } }`, "", "x\n", "", ""},
	{`BEGIN { s="x"; while (s!="") { print s; s="" } }`, "", "x\n", "", ""},
	{`BEGIN { s="x"; while (s) { print s; s="" } }`, "", "x\n", "", ""},
	{"BEGIN { do { print 1 }\nwhile (0) }", "", "1\n", "", ""},
	// regression tests for break and continue with nested loops
	{`
BEGIN {
	for (i = 0; i < 1; i++) {
		for (j = 0; j < 1; j++) {
			print i, j
		}
		break
	}
}
`, "", "0 0\n", "", ""},
	{`
BEGIN {
	for (i = 0; i < 1; i++) {
		for (j = 0; j < 1; j++) {
			print i, j
		}
		continue
	}
}
`, "", "0 0\n", "", ""},

	// next and nextfile statements (more tests of nextfile in goawk_test.go)
	{`{ if (NR==2) next; print }`, "a\nb\nc", "a\nc\n", "", ""},
	{`{ if (NR==2) f(); print }  function f() { next }`, "a\nb\nc", "a\nc\n", "", ""},
	{`BEGIN { next }`, "", "", "parse error at 1:9: next can't be inside BEGIN or END", "BEGIN"},
	{`END { next }`, "", "", "parse error at 1:7: next can't be inside BEGIN or END", "END"},
	{`{ if (NR==2) nextfile; print }`, "a\nb\nc", "a\n", "", ""},
	{`{ if (NR==2) f(); print }  function f() { nextfile }`, "a\nb\nc", "a\n", "", ""},
	{`BEGIN { nextfile }`, "", "", "parse error at 1:9: nextfile can't be inside BEGIN or END", "BEGIN"},
	{`END { nextfile }`, "", "", "parse error at 1:7: nextfile can't be inside BEGIN or END", "END"},

	// Arrays, "in", and delete
	{`BEGIN { a["x"] = 3; print "x" in a, "y" in a }`, "", "1 0\n", "", ""},
	{`BEGIN { a["x"] = 3; a["y"] = 4; delete a["x"]; for (k in a) print k, a[k] }`, "", "y 4\n", "", ""},
	{`BEGIN { a["x"] = 3; a["y"] = 4; for (k in a) delete a[k]; for (k in a) print k, a[k] }`, "", "", "", ""},
	{`BEGIN { a["x"]; "y" in a; for (k in a) print k, a[k] }`, "", "x \n", "", ""},
	{`BEGIN { a[] }`, "", "", "parse error at 1:11: expected expression instead of ]", "syntax error"},
	{`BEGIN { delete a[] }`, "", "", "parse error at 1:18: expected expression instead of ]", "syntax error"},
	{"BEGIN {", "", "", "parse error at 1:8: expected } instead of EOF", "end of string"},
	{"BEGIN {\n", "", "", "parse error at 1:8: expected } instead of EOF", "end of string"},
	{"BEGIN {\r\n", "", "", "parse error at 1:8: expected } instead of EOF", "end of string"},
	{"BEGIN {\nx = 1\n", "", "", "parse error at 2:6: expected } instead of EOF", "end of string"},
	{"BEGIN {\n\n", "", "", "parse error at 2:1: expected } instead of EOF", "end of string"},
	{`BEGIN { a["x"] = 3; a["y"] = 4; delete a; for (k in a) print k, a[k] }`, "", "", "", ""},
	{`function f(a) { print "x" in a, "y" in a }  BEGIN { b["x"] = 3; f(b) }`, "", "1 0\n", "", ""},

	// Unary expressions: ! + -
	{`BEGIN { print !42, !1, !0, !!42, !!1, !!0 }`, "", "0 0 1 1 1 0\n", "", ""},
	{`BEGIN { print !42, !1, !0, !!42, !!1, !!0 }`, "", "0 0 1 1 1 0\n", "", ""},
	{`BEGIN { print +4, +"3", +0, +-3, -3, - -4, -"3" }`, "", "4 3 0 -3 -3 4 -3\n", "", ""},
	{`BEGIN { $0="0"; print !$0 }`, "", "0\n", "", ""},
	{`BEGIN { $0="1"; print !$0 }`, "", "0\n", "", ""},
	{`{ print !$0 }`, "0\n", "1\n", "", ""},
	{`{ print !$0 }`, "1\n", "0\n", "", ""},
	{`!seen[$0]++`, "1\n2\n3\n2\n3\n3\n", "1\n2\n3\n", "", ""},
	{`!seen[$0]--`, "1\n2\n3\n2\n3\n3\n", "1\n2\n3\n", "", ""},

	// Comparison expressions: == != < <= > >=
	{`BEGIN { print (1==1, 1==0, "1"==1, "1"==1.0) }`, "", "1 0 1 1\n", "", ""},
	{`{ print ($0=="1", $0==1) }`, "1\n1.0\n+1", "1 1\n0 1\n0 1\n", "", ""},
	{`{ print ($1=="1", $1==1) }`, "1\n1.0\n+1", "1 1\n0 1\n0 1\n", "", ""},
	{`BEGIN { print (1!=1, 1!=0, "1"!=1, "1"!=1.0) }`, "", "0 1 0 0\n", "", ""},
	{`{ print ($0!="1", $0!=1) }`, "1\n1.0\n+1", "0 0\n1 0\n1 0\n", "", ""},
	{`{ print ($1!="1", $1!=1) }`, "1\n1.0\n+1", "0 0\n1 0\n1 0\n", "", ""},
	{`BEGIN { print (0<1, 1<1, 2<1, "12"<"2") }`, "", "1 0 0 1\n", "", ""},
	{`{ print ($1<2) }`, "1\n1.0\n+1", "1\n1\n1\n", "", ""},
	{`BEGIN { print (0<=1, 1<=1, 2<=1, "12"<="2") }`, "", "1 1 0 1\n", "", ""},
	{`{ print ($1<=2) }`, "1\n1.0\n+1", "1\n1\n1\n", "", ""},
	{`BEGIN { print (0>1, 1>1, 2>1, "12">"2") }`, "", "0 0 1 0\n", "", ""},
	{`{ print ($1>2) }`, "1\n1.0\n+1", "0\n0\n0\n", "", ""},
	{`BEGIN { print (0>=1, 1>=1, 2>=1, "12">="2") }`, "", "0 1 1 0\n", "", ""},
	{`{ print ($1>=2) }`, "1\n1.0\n+1", "0\n0\n0\n", "", ""},
	{`{ print($0<2) }`, "10", "0\n", "", ""},
	{`{ print($1<2) }`, "10", "0\n", "", ""},
	{`{ print($1<2) }`, "10x", "1\n", "", ""},
	{`BEGIN { $0="10"; print($0<2) }`, "", "1\n", "", ""},
	{`BEGIN { $1="10"; print($1<2) }`, "", "1\n", "", ""},
	{`BEGIN { $1="10x"; print($1<2) }`, "", "1\n", "", ""},

	// Short-circuit && and || operators
	{`
function t() { print "t"; return 2 }
function f() { print "f"; return 0 }
BEGIN {
	print f() && f()
	print f() && t()
	print t() && f()
	print t() && t()
}
`, "", "f\n0\nf\n0\nt\nf\n0\nt\nt\n1\n", "", ""},
	{`
function t() { print "t"; return 2 }
function f() { print "f"; return 0 }
BEGIN {
	print f() || f()
	print f() || t()
	print t() || f()
	print t() || t()
}
`, "", "f\nf\n0\nf\nt\n1\nt\n1\nt\n1\n", "", ""},
	{`BEGIN { print 0&&0, 0&&2, 2&&0, 2&&2 }`, "", "0 0 0 1\n", "", ""},
	{`BEGIN { print 0||0, 0||2, 2||0, 2||2 }`, "", "0 1 1 1\n", "", ""},

	// Other binary expressions: + - * ^ ** / % CONCAT ~ !~
	{`BEGIN { print 1+2, 1+2+3, 1+-2, -1+2, "1"+"2", 3+.14 }`, "", "3 6 -1 1 3 3.14\n", "", ""},
	{`BEGIN { print 1-2, 1-2-3, 1-+2, -1-2, "1"-"2", 3-.14 }`, "", "-1 -4 -1 -3 -1 2.86\n", "", ""},
	{`BEGIN { print 2*3, 2*3*4, 2*-3, -2*3, "2"*"3", 3*.14 }`, "", "6 24 -6 -6 6 0.42\n", "", ""},
	{`BEGIN { print 2/3, 2/3/4, 2/-3, -2/3, "2"/"3", 3/.14 }  # !darwin-gawk`, "", "0.666667 0.166667 -0.666667 -0.666667 0.666667 21.4286\n", "", ""},
	{`BEGIN { print 2%3, 2%3%4, 2%-3, -2%3, "2"%"3", 3%.14 }  # !darwin-gawk`, "", "2 2 2 -2 2 0.06\n", "", ""},
	{`BEGIN { print 2^3, 2^3^3, 2^-3, -2^3, "2"^"3", 3^.14 }`, "", "8 134217728 0.125 -8 8 1.16626\n", "", ""},
	{`BEGIN { print 2**3, 2**3**3, 2**-3, -2**3, "2"**"3", 3**.14 }  # !posix`, "", "8 134217728 0.125 -8 8 1.16626\n", "", ""},
	{`BEGIN { print 1 2, "x" "yz", 1+2 3+4 }`, "", "12 xyz 37\n", "", ""},
	{`BEGIN { print "food"~/oo/, "food"~/[oO]+d/, "food"~"f", "food"~"F", "food"~0 }`, "", "1 1 1 0 0\n", "", ""},
	{`BEGIN { print "food"!~/oo/, "food"!~/[oO]+d/, "food"!~"f", "food"!~"F", "food"!~0 }`, "", "0 0 0 1 1\n", "", ""},
	{`BEGIN { print 1+2*3/4^5%6 7, (1+2)*3/4^5%6 "7" }`, "", "1.005867 0.008789067\n", "", ""},
	{`BEGIN { print 1/0 }`, "", "", "division by zero", "division by zero"},
	{`BEGIN { print 1%0 }`, "", "", "division by zero in mod", "division by zero"},
	{`BEGIN { x /= 0 }`, "", "", "division by zero", "division by zero"},
	{`BEGIN { x %= 0 }`, "", "", "division by zero in mod", "division by zero"},

	// Number, string, and regex expressions
	{`BEGIN { print 1, 1., .1, 1e0, -1, 1e }`, "", "1 1 0.1 1 -1 1\n", "", ""},
	{`BEGIN { print '\"' '\'' 'xy' "z" "'" '\"' }`, "", "\"'xyz'\"\n", "", "invalid char"}, // Check support for single-quoted strings
	{`BEGIN { print "0\n1\t2\r3\a4\b5\f6\v7\x408\xf" }  # !posix`, "", "0\n1\t2\r3\a4\b5\f6\v7@8\x0f\n", "", ""},
	{`BEGIN { print "The \u201cQUICK\u201d brown fox \u1F602" }  # !gawk`, "", "The “QUICK” brown fox 😂\n", "", ""},
	{`{ print /foo/ }`, "food\nfoo\nxfooz\nbar\n", "1\n1\n1\n0\n", "", ""},
	{`/[a-/`, "foo", "", "parse error at 1:1: error parsing regexp: invalid character class range: `a-)`", "terminated"},
	{`/\Q/`, "", "", "parse error at 1:1: error parsing regexp: missing closing ): `(?s:\\Q)`", ""},
	{`/=foo/`, "=foo", "=foo\n", "", ""},
	{`BEGIN { RS="x" } /^a.*c$/`, "a\nb\nc", "a\nb\nc\n", "", ""},
	{`BEGIN { print "-12"+0, "+12"+0, " \t\r\n7foo"+0, ".5"+0, "5."+0, "+."+0 }`, "", "-12 12 7 0.5 5 0\n", "", ""},
	{`BEGIN { print "1e3"+0, "1.2e-1"+0, "1e+1"+0, "1e"+0, "1e+"+0 }`, "", "1000 0.12 10 1 1\n", "", ""},
	{`BEGIN { print -(11102200000000000000000000000000000000 1040000) }`,
		"", "-111022000000000018811401316772863449057198080\n", "", ""},
	{`BEGIN { print atan2(0, 8020020000000e20G-0)}`, "", "0\n", "", ""},
	{`BEGIN { print 1e1000, -1e1000 }  # !gawk`, "", "inf -inf\n", "", ""},
	// Integral values are printed in full (not via OFMT/%g) even when they
	// don't fit in an int64, matching gawk and the one true awk.
	{`BEGIN { print 1e18, 1e19, 1e20, 1.5e19 }`, "", "1000000000000000000 10000000000000000000 100000000000000000000 15000000000000000000\n", "", ""},
	{`BEGIN { print 2^63, 2^64, -1e20 }`, "", "9223372036854775808 18446744073709551616 -100000000000000000000\n", "", ""},
	{`BEGIN { OFMT="%.2f"; print 1e19 }`, "", "10000000000000000000\n", "", ""},
	{`BEGIN { CONVFMT="%.2e"; x=1e19 ""; print x }`, "", "10000000000000000000\n", "", ""},
	{`BEGIN { printf "\x0.\x00.\x0A\x10\xff\xFF\x41" }  # !awk !posix`, "", "\x00.\x00.\n\x10\xff\xffA", "", ""},
	{`BEGIN { printf "\x1.\x01.\x0A\x10\xff\xFF\x41" }  # !posix`, "", "\x01.\x01.\n\x10\xff\xffA", "", ""},
	{`BEGIN { printf "\0\78\7\77\777\0 \141 " }  # !awk`, "", "\x00\a8\a?\xff\x00 a ", "", ""},
	{`BEGIN { printf "\1\78\7\77\777\1 \141 " }`, "", "\x01\a8\a?\xff\x01 a ", "", ""},

	// Unusual number/exponent handling
	{`BEGIN { e="x"; E="X"; print 1e, 1E }`, "", "1x 1X\n", "", ""},
	{`BEGIN { e="x"; E="X"; print 1e1e, 1E1E }`, "", "10x 10X\n", "", ""},
	{`BEGIN { a=2; print 1e+a, 1E+a, 1e+1, 1E+1 }`, "", "12 12 10 10\n", "", ""},
	{`BEGIN { a=2; print 1e-a, 1E-a, 1e-1, 1E-1 }`, "", "1-2 1-2 0.1 0.1\n", "", ""},
	{`BEGIN { print 1e+ }`, "", "", "parse error at 1:19: expected expression instead of }", "syntax error"},
	{`BEGIN { print 1e- }`, "", "", "parse error at 1:19: expected expression instead of }", "syntax error"},

	// Conditional ?: expression
	{`{ print /x/?"t":"f" }`, "x\ny\nxx\nz\n", "t\nf\nt\nf\n", "", ""},
	{`BEGIN { print 1?2?3:4:5, 1?0?3:4:5, 0?2?3:4:5 }`, "", "3 4 5\n", "", ""},
	{`BEGIN { $0="0"; print ($0?1:0) }`, "", "1\n", "", ""},
	{`{ print $0?1:0 }`, "0\n", "0\n", "", ""},
	{`{ print $0?1:0 }`, "1\n", "1\n", "", ""},
	{`BEGIN { $0="1"; print ($0?1:0) }`, "", "1\n", "", ""},
	{`BEGIN { print 0?1:0, 1?1:0, ""?1:0, "0"?1:0, "1"?1:0, x?1:0 }`, "", "0 1 0 1 1 0\n", "", ""},

	// Built-in variables (special variables)
	{`BEGIN { print ARGC; ARGC=42; print ARGC }  # !gawk`, "", "1\n42\n", "", ""}, // ARGC is properly tested in goawk_test.go
	{`BEGIN { ARGC=1234567 }`, "", "", "ARGC set too large: 1234567", ""},
	{`BEGIN { ARGC=1e20 }  # !gawk - gawk doesn't flag this`, "", "", "ARGC set too large: " + strconv.Itoa(math.MaxInt), ""},
	{`
BEGIN {
	print CONVFMT, 1.2345678 ""
	CONVFMT = "%.3g"
	print CONVFMT, 1.234567 ""
	CONVFMT = "%g"
	print CONVFMT, 12345.678 ""
}`, "", "%.6g 1.23457\n%.3g 1.23\n%g 12345.7\n", "", ""},
	// A CONVFMT that isn't a plain float conversion still converts like other AWKs
	{`BEGIN { CONVFMT = "%d"; print 1234.5678 "" }`, "", "1234\n", "", ""},
	{`BEGIN { CONVFMT = "%i"; print 1234.5678 "" }`, "", "1234\n", "", ""},
	{`BEGIN { CONVFMT = "%u"; print 1234.5678 "" }`, "", "1234\n", "", ""},
	{`BEGIN { CONVFMT = "%x"; print 1234.5678 "" }`, "", "4d2\n", "", ""},
	{`BEGIN { CONVFMT = "%o"; print 1234.5678 "" }`, "", "2322\n", "", ""},
	{`BEGIN { CONVFMT = "%e"; print 1234.5678 "" }  # !windows-gawk`, "", "1.234568e+03\n", "", ""},
	{`BEGIN { CONVFMT = "%#.3g"; x = 2.5 ""; CONVFMT = "[%08.3f]"; print x, 3.14159 "" }`, "", "2.50 [0003.142]\n", "", ""},
	{`BEGIN { CONVFMT = "x%dy"; print 1234.5678 "" }`, "", "x1234y\n", "", ""},
	{`BEGIN { CONVFMT = "abc"; print 1234.5678 "" }`, "", "abc\n", "", ""},
	{`BEGIN { CONVFMT = ""; print "[" 1234.5678 "" "]" }`, "", "[]\n", "", ""},
	{`BEGIN { CONVFMT = "%%"; print 1234.5678 "" }`, "", "%\n", "", ""},
	// As with printf, our %c is byte-based unless -chars is given (like mawk, unlike Gawk)
	{`BEGIN { CONVFMT = "%c"; print 1234.5678 "" }  # !gawk`, "", "\xd2\n", "", ""},
	// An invalid conversion is used as a literal string, like Gawk (--posix Gawk is a fatal error)
	{`BEGIN { CONVFMT = "%z"; print 1234.5678 "" }  # !posix`, "", "%z\n", "", ""},
	// So is a format needing more than one argument (here Gawk is a fatal error either way)
	{`BEGIN { CONVFMT = "%d %d"; print 1234.5678 "" }  # !awk !gawk`, "", "%d %d\n", "", ""},
	// A CONVFMT with an %s conversion would recurse, as %s converts using CONVFMT.
	// We produce an empty string; Gawk and mawk print nothing at all here.
	{`BEGIN { CONVFMT = "%s"; print "[" 1234.5678 "" "]" }  # !awk !gawk`, "", "[]\n", "", ""},
	{`BEGIN { CONVFMT = "x%sy"; print "[" 1234.5678 "" "]" }  # !awk !gawk`, "", "[]\n", "", ""},
	// Integers and inf/nan never use CONVFMT
	{`BEGIN { CONVFMT = "%c"; print 65 "" }`, "", "65\n", "", ""},
	{`BEGIN { CONVFMT = "%d"; print log(0) "" }  # !awk !gawk`, "", "-inf\n", "", ""},
	// CONVFMT is used for array subscripts too
	{`BEGIN { CONVFMT = "%d"; a[1.5] = 1; for (k in a) print k }`, "", "1\n", "", ""},
	{`BEGIN { FILENAME = "foo"; print FILENAME }`, "", "foo\n", "", ""},
	{`BEGIN { FILENAME = "123.0"; print (FILENAME==123) }`, "", "0\n", "", ""},
	// Other FILENAME behaviour is tested in goawk_test.go
	{`BEGIN { FNR = 123; print FNR }`, "", "123\n", "", ""},
	{`{ print FNR, $0 }`, "a\nb\nc", "1 a\n2 b\n3 c\n", "", ""},
	{`{ print NR, FNR } END { print NR, FNR }`, "a\nb\nc\n", "1 1\n2 2\n3 3\n3 3\n", "", ""},
	// Other FNR behaviour is tested in goawk_test.go
	{`BEGIN { print "|" FS "|"; FS="," } { print $1, $2 }`, "a b\na,b\nx,,y", "| |\na b \na b\nx \n", "", ""},
	{`BEGIN { FS="," } { print NF, "<"$1">", "<"$NF">" }`, "a,b,c\nx\n,y,,\n,\nz,w", "3 <a> <c>\n1 <x> <x>\n4 <> <>\n2 <> <>\n2 <z> <w>\n", "", ""},
	{`BEGIN { print "|" FS "|"; FS="\\." } { print $1, $2 }`, "a b\na.b\nx..y", "| |\na b \na b\nx \n", "", ""},
	// ASCII unit and record separator
	{`BEGIN { FS="\x1f"; RS="\x1e"; OFS="," } { print $1, $2, $3 }  # !posix`,
		"id\x1fname\x1fage\x1e1\x1fBob \"Billy\" Smith\x1f42\x1e2\x1fJane\nBrown\x1f37",
		"id,name,age\n1,Bob \"Billy\" Smith,42\n2,Jane\nBrown,37\n", "", ""},
	// Unicode unit and record separator (skip on Windows under gawk due to Unicode command line issues)
	{`BEGIN { FS="␟"; RS="␞"; OFS="," } { print $1, $2, $3 }  # !windows-gawk !posix`,
		"id␟name␟age␞1␟Bob \"Billy\" Smith␟42␞2␟Jane\nBrown␟37",
		"id,name,age\n1,Bob \"Billy\" Smith,42\n2,Jane\nBrown,37\n", "", ""},
	{`BEGIN { FS="\\" } { print $1, $2 }`, "a\\b", "a b\n", "", ""},
	{`BEGIN { RS="x"; FS=",.*," } { for (i=1; i<=NF; i++) print $i }`, "one,\n,two", "one\ntwo\n", "", ""},
	{`BEGIN { FS="x"; RS=",.*," } { print }  # !posix`, "one,\n,two", "one\ntwo\n", "", ""},
	{`{ print NF }`, "\na\nc d\ne f g", "0\n1\n2\n3\n", "", ""},
	{`BEGIN { NR = 123; print NR }`, "", "123\n", "", ""},
	{`{ print NR, $0 }`, "a\nb\nc", "1 a\n2 b\n3 c\n", "", ""},
	{`
BEGIN {
	print OFMT, 1.2345678
	OFMT = "%.3g"
	print OFMT, 1.234567
	OFMT = "%G"
	print OFMT, 0.666666666666
}`, "", "%.6g 1.23457\n%.3g 1.23\n%G 0.666667\n", "", ""},
	{`BEGIN { OFMT = "%e"; print OFMT, 12345.678 }  # !windows-gawk`, "", "%e 1.234568e+04\n", "", ""}, // Windows Gawk prints exponent as "+004"
	// An OFMT that isn't a plain float conversion, as with CONVFMT above
	{`BEGIN { OFMT = "%d"; print 1234.5678 }`, "", "1234\n", "", ""},
	{`BEGIN { OFMT = "%x"; print 1234.5678 }`, "", "4d2\n", "", ""},
	{`BEGIN { OFMT = "abc"; print 1234.5678 }`, "", "abc\n", "", ""},
	{`BEGIN { OFMT = "%c"; print 65 }`, "", "65\n", "", ""}, // integers don't use OFMT
	// Unlike CONVFMT, an %s conversion in OFMT is fine: it converts using CONVFMT
	{`BEGIN { OFMT = "%s"; print 1234.5678 }`, "", "1234.57\n", "", ""},
	{`BEGIN { OFMT = "%s"; CONVFMT = "%d"; print 1234.5678 }`, "", "1234\n", "", ""},
	// OFS and ORS are tested above
	{`BEGIN { print RSTART, RLENGTH; RSTART=5; RLENGTH=42; print RSTART, RLENGTH; } `, "",
		"0 0\n5 42\n", "", ""},
	{`BEGIN { print RS }`, "", "\n\n", "", ""},
	{`BEGIN { print RS; RS="|"; print RS }  { print }`, "a b|c d|", "\n\n|\na b\nc d\n", "", ""},
	{`BEGIN { RS=""; FS="\n" }  { printf "%d (%d):\n", NR, NF; for (i=1; i<=NF; i++) print $i }`,
		"a\n\nb\nc",
		"1 (1):\na\n2 (2):\nb\nc\n", "", ""},
	{`BEGIN { RS=""; FS="\n" }  { printf "%d (%d):\n", NR, NF; for (i=1; i<=NF; i++) print $i }`,
		"1\n2\n\na\nb",
		"1 (2):\n1\n2\n2 (2):\na\nb\n", "", ""},
	{`BEGIN { RS=""; FS="\n" }  { printf "%d (%d):\n", NR, NF; for (i=1; i<=NF; i++) print $i }`,
		"a b\nc d\n\ne f\n\n\n  \n\n\ng h\n\n\n",
		"1 (2):\na b\nc d\n2 (1):\ne f\n3 (1):\n  \n4 (1):\ng h\n", "", ""},
	{`BEGIN { RS=""; FS="\n" }  { printf "%d (%d):\n", NR, NF; for (i=1; i<=NF; i++) print $i }`,
		"\n\na b\n\nc d\n",
		"1 (1):\na b\n2 (1):\nc d\n", "", ""},
	{`BEGIN { RS=""; FS="\n" }  { printf "%d (%d):\n", NR, NF; for (i=1; i<=NF; i++) print $i }  # !awk !gawk - they don't handle CR LF with RS==""`,
		"\r\n\r\na b\r\n\r\nc d\r\n",
		"1 (1):\na b\n2 (1):\nc d\n", "", ""},
	{`BEGIN { RS=""; FS="X" }  { printf "%d (%d):\n", NR, NF; for (i=1; i<=NF; i++) printf "%s|", $i }`,
		"aXb\ncXd\n\neXf\n\n\n  \n\n\ngXh\n\n\n",
		"1 (4):\na|b|c|d|2 (2):\ne|f|3 (1):\n  |4 (2):\ng|h|", "", ""},
	{`BEGIN { RS = "" }  { print "got", $0 }`,
		"\n\n\n\n", "", "", ""},
	{`BEGIN { RS="\n" }  { print }`, "a\n\nb\nc", "a\n\nb\nc\n", "", ""},
	{`BEGIN { RS="ö" }  { print }  # !windows-gawk`, "1ötwoöthree", "1\ntwo\nthree\n", "", ""},
	{`BEGIN { RS="\\.+" }  { print }  # !posix`, "1.two..three...4.", "1\ntwo\nthree\n4\n", "", ""},
	{`BEGIN { RS = "\n|( *[[:upper:]]+ *)" } { print "Record =", $0,"and RT = [" RT "]" }  # !posix`, // from https://www.gnu.org/software/gawk/manual/html_node/gawk-split-records.html
		"record 1 AAAA record 2 BBBB record 3\n",
		`Record = record 1 and RT = [ AAAA ]
Record = record 2 and RT = [ BBBB ]
Record = record 3 and RT = [
]
`, "", ""},
	{`BEGIN { RS = "\n|( *[[:upper:]]+ *)" } { print "Record =", $0,"and RT = [" RT "]" }  # !posix`,
		"record 1 AAAA record 2 BBBB record 3",
		`Record = record 1 and RT = [ AAAA ]
Record = record 2 and RT = [ BBBB ]
Record = record 3 and RT = []
`, "", ""},
	{`BEGIN { RS=".." } { print $0 RT }  # !posix`, "foo bar bazz", "fo\no \nba\nr \nba\nzz\n", "", ""},
	// Dynamically changing RS (regex) between records
	{`BEGIN { RS="\\.+" } NR==2 { RS="x+" } { print NR, $0 }  # !posix !awk`, "1.2..3xxx4x5", "1 1\n2 2\n3 3\n4 4\n5 5\n", "", ""},
	// Dynamically changing RS between different kinds of separator
	{`BEGIN { RS="x" } NR==1 { RS="," } { print NR, $0 }`, "axb,c,d", "1 a\n2 b\n3 c\n4 d\n", "", ""},
	{`NR==1 { RS="," } { print NR, $0 }`, "a\nb,c,d", "1 a\n2 b\n3 c\n4 d\n", "", ""},
	{`BEGIN { RS="," } NR==1 { RS="\n" } { print NR, $0 }`, "a,b\nc,d", "1 a\n2 b\n3 c,d\n", "", ""},
	{`BEGIN { RS="x" } NR==1 { RS="\\.+" } { print NR, $0 }  # !posix`, "axb..c..d", "1 a\n2 b\n3 c\n4 d\n", "", ""},
	{`BEGIN { RS="\\.+" } NR==1 { RS="x" } { print NR, $0 }  # !posix`, "a..bxcxd", "1 a\n2 b\n3 c\n4 d\n", "", ""},
	{`NR==1 { RS="" } { print NR ": " $0 }`, "a\nb\n\nc\nd\n", "1: a\n2: b\n3: c\nd\n", "", ""},
	{`BEGIN { RS="" } NR==1 { RS="\n" } { print NR ": " $0 }`, "a\nb\n\nc\n\n\nd\n", "1: a\nb\n2: c\n3: \n4: \n5: d\n", "", ""},
	{`BEGIN { RS="\\.+" } NR==1 { RS="" } { print NR ": " $0 }  # !posix`, "a..b\n\nc\nd", "1: a\n2: b\n3: c\nd\n", "", ""},
	{`BEGIN { RS="" } NR==1 { RS="\\.+" } { print NR ": " $0 }  # !posix`, "a\n\nb..c..d", "1: a\n2: b\n3: c\n4: d\n", "", ""},
	// Windows line endings are still handled after changing RS to "\n"
	{`BEGIN { RS="," } NR==1 { RS="\n" } { print NR, length($0) }  # !awk !gawk - they keep the CR`, "a,b\r\nc\r\n", "1 1\n2 1\n3 1\n", "", ""},
	{`
# Regression test for https://github.com/benhoyt/goawk/issues/143
BEGIN { RS=".{9}" }
NR==1 { $0=substr(RT,1,8); RS=substr(RT,9,1) }
{ print $0 }
# !posix !awk
`, "UNA:+,? 'UNB+UNOC:3+4042805000102:14+4016001000655:14+201231:0206+EC33218279A++TL'UNH+1+MSCONS:D:04B:UN:2.3'BGM+7+EC33218279A-1+9'DTM+137:202012310206:203'RFF+Z13:13018'NAD+MS+4042805000102::9'NAD+MR+4016001000655::9'UNS+D'NAD+DP'LOC+172+DE00108108359V0000000000000088446'DTM+163:202012300000?+01:303",
		"UNA:+,? \n" +
			`UNB+UNOC:3+4042805000102:14+4016001000655:14+201231:0206+EC33218279A++TL
UNH+1+MSCONS:D:04B:UN:2.3
BGM+7+EC33218279A-1+9
DTM+137:202012310206:203
RFF+Z13:13018
NAD+MS+4042805000102::9
NAD+MR+4016001000655::9
UNS+D
NAD+DP
LOC+172+DE00108108359V0000000000000088446
DTM+163:202012300000?+01:303
`, "", ""},
	{`BEGIN { RT="foo"; print RT }`, "", "foo\n", "", ""},
	{`
BEGIN {
	print SUBSEP
	a[1, 2] = "onetwo"
	print a[1, 2]
	for (k in a) {
		print k, a[k]
	}
	delete a[1, 2]
	SUBSEP = "|"
	print SUBSEP
	a[1, 2] = "onetwo"
	print a[1, 2]
	for (k in a) {
		print k, a[k]
	}
}`, "", "\x1c\nonetwo\n1\x1c2 onetwo\n|\nonetwo\n1|2 onetwo\n", "", ""},
	// Ensure we use the value of FS when the record was read (not when the
	// fields are lazily split).
	{`{ FS=","; print $1; print $2 }`, "a,b c", "a,b\nc\n", "", ""},
	{`{ FS="X+"; print $1; print $2 }`, "aXXb c", "aXXb\nc\n", "", ""},
	{`BEGIN { FS="," } { print $1; print $2 }`, "a,b c", "a\nb c\n", "", ""},
	{`BEGIN { FS="X+" } { print $1; print $2 }`, "aXXb c", "a\nb c\n", "", ""},

	// Handling of integer special variables
	{`BEGIN { print "NF", NF, "NR", NR, "FNR", FNR, "RSTART", RSTART, "RLENGTH", RLENGTH, "ARGC>0", (ARGC>0) }`,
		"", "NF 0 NR 0 FNR 0 RSTART 0 RLENGTH 0 ARGC>0 1\n", "", ""},
	{`BEGIN { NF = "x"; print NF } { print NF }`, "a\na b c\n", "x\n1\n3\n", "", ""},
	{`BEGIN { NF = "3.14x"; print NF } { print NF }`, "a\na b c\n", "3.14x\n1\n3\n", "", ""},
	{`BEGIN { NR = "x"; print NR } { print NR }`, "a\nb\n", "x\n1\n2\n", "", ""},
	{`BEGIN { NR = "3.14x"; print NR } { print NR }  # !awk !gawk`, "a\nb\n", "3.14x\n4.14\n5.14\n", "", ""},
	{`BEGIN { FNR = "x"; print FNR } { print FNR }`, "a\nb\n", "x\n1\n2\n", "", ""},
	{`BEGIN { FNR = "3.14x"; print FNR } { print FNR }  # !awk !gawk`, "a\nb\n", "3.14x\n1\n2\n", "", ""},
	{`BEGIN { RSTART = "x"; print RSTART; match("foo", /o/); print RSTART }`, "", "x\n2\n", "", ""},
	{`BEGIN { RSTART = "3.14x"; print RSTART; match("foo", /o/); print RSTART }`, "", "3.14x\n2\n", "", ""},
	{`BEGIN { RLENGTH = "x"; print RLENGTH; match("foo", /o+/); print RLENGTH }`, "", "x\n2\n", "", ""},
	{`BEGIN { RLENGTH = "3.14x"; print RLENGTH; match("foo", /o+/); print RLENGTH }`, "", "3.14x\n2\n", "", ""},
	{`BEGIN { ARGC = "x"; print ARGC }`, "", "x\n", "", ""},
	{`BEGIN { ARGC = "3.14x"; print ARGC }`, "", "3.14x\n", "", ""},

	// Field expressions and assignment (and interaction with NF)
	{`{ print NF; NF=1; $2="two"; print $0, NF }`, "\n", "0\n two 2\n", "", ""},
	{`{ print NF; NF=2; $2="two"; print $0, NF}`, "\n", "0\n two 2\n", "", ""},
	{`{ print NF; NF=3; $2="two"; print $0, NF}`, "a b c\n", "3\na two c 3\n", "", ""},
	{`{ print; print $1, $3, $NF }`, "a b c d e", "a b c d e\na c e\n", "", ""},
	{`{ print $1,$3; $2="x"; print; print $2 }`, "a b c", "a c\na x c\nx\n", "", ""},
	{`{ print; $0="x y z"; print; print $1, $3 }`, "a b c", "a b c\nx y z\nx z\n", "", ""},
	{`{ print $1^2 }`, "10", "100\n", "", ""},
	{`{ print $-1 }`, "a\nb c\nd e f\n", "a\nc\nf\n", "", "field -1"},
	{`{ print $-2 }`, "a\nb c\nd e f\n", "\nb\ne\n", "", "field -2"},
	{`{ print $-3 }`, "a\nb c\nd e f\n", "\n\nd\n", "", "field -3"},
	{`{ $-1="x"; print }`, "a\nb c\nd e f\n", "x\nb x\nd e x\n", "", "field -1"},
	{`{ $-2="y"; print }`, "a\nb c\nd e f\n", "a\ny c\nd y f\n", "", "field -2"},
	{`{ $-3="z"; print }`, "a\nb c\nd e f\n", "a\nb c\nz e f\n", "", "field -3"},
	{`{ NF=-1; }  # !awk - awk allows setting negative NF`,
		"x", "", "NF set to negative value: -1", "negative value"},
	{`{ NF=1234567; }`, "x", "", "NF set too large: 1234567", ""},
	{`BEGIN { $1234567=1 }`, "", "", "field index too large: 1234567", ""},
	{`{ NF=1e20; }  # !darwin-gawk - gawk on macOS behaves differently`, "x", "", "NF set too large: " + strconv.Itoa(math.MaxInt), "NF set"},
	{`BEGIN { $1e20=1 }  # !darwin-gawk - gawk on macOS behaves differently`, "", "", "field index too large: " + strconv.Itoa(math.MaxInt), "access field"},
	{`BEGIN { $1e20++ }  # !darwin-gawk - gawk on macOS behaves differently`, "", "", "field index too large: " + strconv.Itoa(math.MaxInt), "access field"},
	{`BEGIN { $1e20+=1 }  # !darwin-gawk - gawk on macOS behaves differently`, "", "", "field index too large: " + strconv.Itoa(math.MaxInt), "access field"},
	{`{ print "[" $1e20 "][" $(-1e20) "]" }  # !gawk - gawk errors on these`, "a b c", "[][]\n", "", ""},
	{`0 in FS  # !awk - doesn't flag this as an error`, "x", "",
		`parse error at 1:6: can't use scalar "FS" as array`, "array"},
	{`{ $$0++; print $0 }`, "2 3 4", "3\n", "", ""},
	{`BEGIN { $0="3 4 5 6 7 8 9"; a=3; print $$a++++; print }`, "", "7\n3 4 6 6 8 8 9\n", "", ""},
	{`BEGIN { n = split("12345", a, ""); i = 1; a[a[a[1]++]++]++; for (i=1;i<=n;i++) printf a[i]; print }`, "", "33345\n", "", ""},
	{`
BEGIN {
    a[1] = "ciao"
    a[2] = "."
    a[3] = ".."
    print gsub("ciao", "hello", a[gsub(".", ",", a[gsub(".", ",", a[f()])])])
    print a[1]
    print a[2]
    print a[3]
}

function f() {
    print "f"
    return 3
}
`, "", "f\n1\nhello\n,\n,,\n", "", ""},

	// Lots of NF tests with different combinations of NF, $, and number
	// of input fields. Some of these cause segmentation faults on awk
	// (but work fine on gawk and mawk).
	{`{ NF=1; $1="x"; print $0; print NF }`, "a", "x\n1\n", "", ""},
	{`{ NF=1; $1="x"; print $0; print NF }`, "a b", "x\n1\n", "", ""},
	{`{ NF=1; $1="x"; print $0; print NF }`, "a b c", "x\n1\n", "", ""},
	{`{ NF=1; $2="x"; print $0; print NF }`, "a", "a x\n2\n", "", ""},
	{`{ NF=1; $2="x"; print $0; print NF }`, "a b", "a x\n2\n", "", ""},
	{`{ NF=1; $2="x"; print $0; print NF }`, "a b c", "a x\n2\n", "", ""},
	{`{ NF=1; $3="x"; print $0; print NF }`, "a", "a  x\n3\n", "", ""},
	{`{ NF=1; $3="x"; print $0; print NF }  # !awk - awk differs from gawk (but gawk seems right)`,
		"a b", "a  x\n3\n", "", ""},
	{`{ NF=1; $3="x"; print $0; print NF }  # !awk - awk differs from gawk (but gawk seems right)`,
		"a b c", "a  x\n3\n", "", ""},
	{`{ NF=2; $1="x"; print $0; print NF }`, "a", "x \n2\n", "", ""},
	{`{ NF=2; $1="x"; print $0; print NF }`, "a b", "x b\n2\n", "", ""},
	{`{ NF=2; $1="x"; print $0; print NF }`, "a b c", "x b\n2\n", "", ""},
	{`{ NF=2; $2="x"; print $0; print NF }`, "a", "a x\n2\n", "", ""},
	{`{ NF=2; $2="x"; print $0; print NF }`, "a b", "a x\n2\n", "", ""},
	{`{ NF=2; $2="x"; print $0; print NF }`, "a b c", "a x\n2\n", "", ""},
	{`{ NF=2; $3="x"; print $0; print NF }`, "a", "a  x\n3\n", "", ""},
	{`{ NF=2; $3="x"; print $0; print NF }`, "a b", "a b x\n3\n", "", ""},
	{`{ NF=2; $3="x"; print $0; print NF }`, "a b c", "a b x\n3\n", "", ""},
	{`{ NF=3; $1="x"; print $0; print NF }  # !awk - segmentation fault`,
		"a", "x  \n3\n", "", ""},
	{`{ NF=3; $1="x"; print $0; print NF }  # !awk - segmentation fault`,
		"a b", "x b \n3\n", "", ""},
	{`{ NF=3; $1="x"; print $0; print NF }`, "a b c", "x b c\n3\n", "", ""},
	{`{ NF=3; $2="x"; print $0; print NF }  # !awk - segmentation fault`,
		"a", "a x \n3\n", "", ""},
	{`{ NF=3; $2="x"; print $0; print NF }  # !awk - segmentation fault`,
		"a b", "a x \n3\n", "", ""},
	{`{ NF=3; $2="x"; print $0; print NF }`, "a b c", "a x c\n3\n", "", ""},
	{`{ NF=3; $3="x"; print $0; print NF }`, "a", "a  x\n3\n", "", ""},
	{`{ NF=3; $3="x"; print $0; print NF }`, "a b", "a b x\n3\n", "", ""},
	{`{ NF=3; $3="x"; print $0; print NF }`, "a b c", "a b x\n3\n", "", ""},

	// Assignment expressions and vars
	{`BEGIN { print x; x = 4; print x; }`, "", "\n4\n", "", ""},
	{`BEGIN { a["foo"]=1; b[2]="x"; k="foo"; print a[k], b["2"] }`, "", "1 x\n", "", ""},
	{`BEGIN { s+=5; print s; s-=2; print s; s-=s; print s }`, "", "5\n3\n0\n", "", ""},
	{`BEGIN { x=2; x*=x; print x; x*=3; print x }`, "", "4\n12\n", "", ""},
	{`BEGIN { x=6; x/=3; print x; x/=x; print x; x/=.6; print x }`, "", "2\n1\n1.66667\n", "", ""},
	{`BEGIN { x=12; x%=5; print x }`, "", "2\n", "", ""},
	{`BEGIN { x=2; x^=5; print x; x^=0.5; print x }`, "", "32\n5.65685\n", "", ""},
	{`BEGIN { x=2; x**=5; print x; x**=0.5; print x }  # !posix`, "", "32\n5.65685\n", "", ""},
	{`{ $2+=10; print; $3/=2; print }`, "1 2 3", "1 12 3\n1 12 1.5\n", "", ""},
	{`BEGIN { a[2] += 1; a["2"] *= 3; print a[2] }`, "", "3\n", "", ""},
	{`function inc(x, n) { x += n; return x }  BEGIN { print inc(3, 2) }`, "", "5\n", "", ""},
	{`function inca(a, k, n) { a[k] += n }  BEGIN { b["x"]=7; inca(b, "x", 2); print b["x"] }`, "", "9\n", "", ""},
	{`BEGIN { NF += 3; print NF }`, "", "3\n", "", ""},
	{`BEGIN { x=1; x += x+=3; print x }`, "", "8\n", "", ""},
	{`BEGIN { if (1&&x=2) print "t", x }`, "", "t 2\n", "", ""},
	{`BEGIN { if (0||x+=2) print "t", x }`, "", "t 2\n", "", ""},
	{`BEGIN { print(1&&x=2, 1||x=2, 1~x=2, 1!~x=2, 1==x=2, 1!=x=2, 1<x=2, 1<=x=2, 1>x=2, 1>=x=2); print x }`,
		"", "1 1 0 1 0 1 1 1 0 0\n2\n", "", ""},
	{`BEGIN { print a[f()]+=g(); print a["x"] }  function f() { print "f"; return "x" }  function g() { print "g"; return 1 }`,
		"", "g\nf\n1\n1\n", "", ""},
	{`{ print $f()+=g(); print }  function f() { print "f"; return 2 }  function g() { print "g"; return 1 }`,
		"1 2 3", "g\nf\n3\n1 3 3\n", "", ""},
	{`BEGIN { x += x++; print x }`, "", "1\n", "", ""},
	{`BEGIN { print(x += x++); print x }`, "", "1\n1\n", "", ""},

	// Incr/decr expressions
	{`BEGIN { print x++; print x }`, "", "0\n1\n", "", ""},
	{`BEGIN { print x; print x++; print ++x; print x }`, "", "\n0\n2\n2\n", "", ""},
	{`BEGIN { print x; print x--; print --x; print x }`, "", "\n0\n-2\n-2\n", "", ""},
	{`BEGIN { s++; s++; print s }`, "", "2\n", "", ""},
	{`BEGIN { y=" "; --x[y = y y]; print length(y) }`, "", "2\n", "", ""},
	{`BEGIN { x[y++]++; print y }`, "", "1\n", "", ""},
	{`BEGIN { x[y++] += 3; print y }`, "", "1\n", "", ""},
	{`BEGIN { $(y++)++; print y }`, "", "1\n", "", ""},
	{`BEGIN { print "s" ++n; print "s" --n }`, "", "s1\ns0\n", "", ""},
	{`function inc(x) { x++; return x }  BEGIN { print inc(3) }`, "", "4\n", "", ""},
	{`function inca(a, k) { a[k]++ }  BEGIN { b["x"]=7; inca(b, "x"); print b["x"] }`, "", "8\n", "", ""},
	{`BEGIN { NF++; print NF }`, "", "1\n", "", ""},
	{"{ print $++n; print $--n }", "x y", "x\nx y\n", "", ""},
	{"{ print $++a }", "1 2 3\na b c\nd e f\n", "1\nb\nf\n", "", ""},
	{"BEGIN{ a = 3; b = 7; c = (a)++b; print a, b, c }", "", "3 8 38\n", "", ""},
	{`BEGIN { print ++a[f()]; print a["x"] }  function f() { print "f"; return "x" }`,
		"", "f\n1\n1\n", "", ""},
	{`BEGIN { print a[f()]++; print a["x"] }  function f() { print "f"; return "x" }`,
		"", "f\n0\n1\n", "", ""},
	{`{ print ++$f(); print }  function f() { print "f"; return 2 }`,
		"1 2 3", "f\n3\n1 3 3\n", "", ""},
	{`{ print $f()++; print }  function f() { print "f"; return 2 }`,
		"1 2 3", "f\n2\n1 3 3\n", "", ""},

	// Builtin functions
	{`BEGIN { print sin(0), sin(0.5), sin(1), sin(-1) }`, "", "0 0.479426 0.841471 -0.841471\n", "", ""},
	{`BEGIN { print cos(0), cos(0.5), cos(1), cos(-1) }`, "", "1 0.877583 0.540302 0.540302\n", "", ""},
	{`BEGIN { print exp(0), exp(0.5), exp(1), exp(-1) }`, "", "1 1.64872 2.71828 0.367879\n", "", ""},
	{`BEGIN { print log(0), log(0.5), log(1) }`, "", "-inf -0.693147 0\n", "", ""},
	{`BEGIN { print log(-1) }  # !gawk - gawk prints warning for this as well`,
		"", "nan\n", "", ""},
	{`BEGIN { print sqrt(0), sqrt(2), sqrt(4) }`, "", "0 1.41421 2\n", "", ""},
	{`BEGIN { print int(3.5), int("1.9"), int(4), int(-3.6), int("x"), int("") }`, "", "3 1 4 -3 0 0\n", "", ""},
	// int() must not saturate values outside the int64 range.
	{`BEGIN { print int(1e19) == 1e19, int(-1e19) == -1e19, int(2^63) == 2^63, int(1e300) == 1e300 }`, "", "1 1 1 1\n", "", ""},
	{`BEGIN { x = exp(1000); print int(x), int(-x) }  # !awk !gawk`, "", "inf -inf\n", "", ""},
	{`BEGIN { print int(1e20), int(2^63), int(-1e20) }`, "", "100000000000000000000 9223372036854775808 -100000000000000000000\n", "", ""},
	{`BEGIN { a[1e20]=1; for (i in a) print i }`, "", "100000000000000000000\n", "", ""},
	{`BEGIN { print match("food", "foo"), RSTART, RLENGTH }`, "", "1 1 3\n", "", ""},
	{`BEGIN { print match("x food y", "fo"), RSTART, RLENGTH }`, "", "3 3 2\n", "", ""},
	{`BEGIN { print match("x food y", "fox"), RSTART, RLENGTH }`, "", "0 0 -1\n", "", ""},
	{`BEGIN { print match("x food y", /[fod]+/), RSTART, RLENGTH }`, "", "3 3 4\n", "", ""},
	{`BEGIN { print match("a\nb\nc", /^a.*c$/), RSTART, RLENGTH }`, "", "1 1 5\n", "", ""},
	{`{ print length, length(), length("buzz"), length("") }`, "foo bar", "7 7 4 0\n", "", ""},
	{`{ a[$0]++ } END { print length(a) }  # !posix`, "a\nc\nb\na\na\nb", "3\n", "", ""},
	{`BEGIN { 1 in a; print length(a); a[1]; a[2]=2; a[2]=3; print length(a) }  # !gawk !posix`, "", "0\n2\n", "", ""},
	// There's a quirk in Gawk where "a" has to be referenced as an array first, so skip Gawk for now:
	{`BEGIN { print length(a); a[1]; a[2]=2; a[2]=3; print length(a) }  # !gawk !posix`, "", "0\n2\n", "", ""},
	{`BEGIN { a[1]=1; a[2]=2; a[3]=3; print len(a) } function len(x) { return length(x) }  # !posix`, "", "3\n", "", ""},
	{`BEGIN { print index("foo", "f"), index("foo0", 0), index("foo", "o"), index("foo", "x") }`, "", "1 4 2 0\n", "", ""},
	{`BEGIN { print atan2(1, 0.5), atan2(-1, 0) }`, "", "1.10715 -1.5708\n", "", ""},
	{`BEGIN { print sprintf("%3d", 42) }`, "", " 42\n", "", ""},
	{`BEGIN { print sprintf("%d", 12, 34) }`, "", "12\n", "", ""},
	{`BEGIN { print sprintf("%d") }`, "", "", "format error: got 0 args, expected 1", "not enough arg"},
	{`BEGIN { print sprintf("%d", 12, 34) }`, "", "12\n", "", ""},
	{`BEGIN { print sprintf("% 5d", 42) }`, "", "   42\n", "", ""},
	{`BEGIN { print sprintf("%*s %.*s", 5, "abc", 5, "abcdefghi") }`, "", "  abc abcde\n", "", ""},
	// A negative precision from "*" is taken as if it were omitted, like C. It's truncated to an integer first.
	{`BEGIN { printf "%.*f|%.*s|%.*d|%-*.*d|%05.*d|%.*g|%.*c|", -1, 3.14159, -2, "abc", -1, 5, 4, -1, 7, -1, 42, -1, 3.14159265, -1, "hi" }`, "", "3.141590|abc|5|7   |00042|3.14159|h|", "", ""},
	{`BEGIN { printf "[%.*f][%.*d][%*d][%*d]", -0.5, 3.14159, -0.9, 0, 2.7, 1, -2.7, 1 }`, "", "[3][][ 1][1 ]", "", ""},
	// A nan width or precision is taken as if it were omitted, as is any negative precision
	{`BEGIN { nan = log(-1); inf = -log(0); printf "[%*s|][%.*f][%.*d][%.*d]", nan, "x", -inf, 1.5, -3e9, 1, -1e19, 2 }  # !awk`, "", "[x|][1.500000][1][2]", "", ""},
	{`BEGIN { nan = log(-1); printf "[%.*s]", nan, "abc" }  # !awk !gawk - Gawk casts nan to long: on x86-64 that's negative (omitted), on arm64 it's 0`, "", "[abc]", "", ""},
	{`BEGIN { print substr("food", 1) }`, "", "food\n", "", ""},
	{`BEGIN { print substr("food", 1, 2) }`, "", "fo\n", "", ""},
	{`BEGIN { print substr("food", 1, 4) }`, "", "food\n", "", ""},
	{`BEGIN { print substr("food", 1, 8) }`, "", "food\n", "", ""},
	{`BEGIN { print substr("food", 2) }`, "", "ood\n", "", ""},
	{`BEGIN { print substr("food", 2, 2) }`, "", "oo\n", "", ""},
	{`BEGIN { print substr("food", 2, 3) }`, "", "ood\n", "", ""},
	{`BEGIN { print substr("food", 2, 8) }`, "", "ood\n", "", ""},
	{`BEGIN { print substr("food", 0, 8) }`, "", "food\n", "", ""},
	{`BEGIN { print substr("food", -1, 8) }`, "", "food\n", "", ""},
	{`BEGIN { print substr("food", 5) }`, "", "\n", "", ""},
	{`BEGIN { print substr("food", -1) }`, "", "food\n", "", ""},
	{`BEGIN { print substr("food", 5, 8) }`, "", "\n", "", ""},
	{`BEGIN { print substr("food", 2, -3), substr("fööd", 2, -3) }`, "", " \n", "", ""},
	{`BEGIN { printf "[%s][%s][%s]", substr("food", 1e20), substr("food", 1e20, 3), substr("food", 2, 1e20) }`, "", "[][][ood]", "", ""},
	{`BEGIN { nan = log(-1); printf "[%s][%s]", substr("food", nan), substr("food", 2, nan) }  # !gawk - gawk prints warning for log(-1)`, "", "[food][]", "", ""},
	{`BEGIN { n = split("", a); for (i=1; i<=n; i++) print a[i] }`, "", "", "", ""},
	{`BEGIN { n = split("", a, "."); for (i=1; i<=n; i++) print a[i] }`, "", "", "", ""},
	{`BEGIN { n = split("ab c d ", a); for (i=1; i<=n; i++) print a[i] }`, "", "ab\nc\nd\n", "", ""},
	{`BEGIN { n = split("ab,c,d,", a, ","); for (i=1; i<=n; i++) print a[i] }`, "", "ab\nc\nd\n\n", "", ""},
	{`BEGIN { n = split("ab,c.d,", a, /[,.]/); for (i=1; i<=n; i++) print a[i] }`, "", "ab\nc\nd\n\n", "", ""},
	{`BEGIN { print split("abc", a, /[0-9]*/), a[1] }`, "", "1 abc\n", "", ""},
	{`BEGIN { FS = ",*"; print split("ab,,,cd", a), a[1], a[2] }`, "", "2 ab cd\n", "", ""},
	{`BEGIN { print split(",ab,,,cd,", a, /,*/), "[" a[1] "]", a[2], a[3], "[" a[4] "]" }`, "", "4 [] ab cd []\n", "", ""},
	{`BEGIN { print split("abc", a, //), a[1], a[2], a[3] }`, "", "3 a b c\n", "", ""},
	// Skip these next two on gawk as older gawk had a bug with /./
	{`BEGIN { n = split("aaa", a, /./); print n; for (i=1; i<=n; i++) print a[i] }  # !gawk`, "", "4\n\n\n\n\n", "", ""},
	{`{ n = split($0, a, /./); for (i=1; i<=n; i++) { print i, a[i] } }  # !gawk`, "a.a.a\n", "1 \n2 \n3 \n4 \n5 \n6 \n", "", ""},
	{`BEGIN { n = split("a b\tc", a, / /); print n; for (i=1; i<=n; i++) print a[i] }`, "", "2\na\nb\tc\n", "", ""},
	{`BEGIN { n = split("1 2", a); print (n, a[1], a[2], a[1]==1, a[2]==2) }`, "", "2 1 2 1 1\n", "", ""},
	{`BEGIN { x = "1.2.3"; print sub(/\./, ",", x); print x }`, "", "1\n1,2.3\n", "", ""},
	{`BEGIN { x = "1.2.3"; print sub(/\./, ",\\", x); print x }`, "", "1\n1,\\2.3\n", "", ""},
	{`BEGIN { a["x"] = "1.2.3"; print sub(/\./, ",", a[f()]); print a["x"] }  function f() { print "f"; return "x" }`,
		"", "f\n1\n1,2.3\n", "", ""},
	{`{ print sub(/\./, ",", $f()); print }  function f() { print "f"; return 2 }`,
		"x 1.2.3 y", "f\n1\nx 1,2.3 y\n", "", ""},
	{`{ print sub(/\./, ","); print $0 }`, "1.2.3", "1\n1,2.3\n", "", ""},
	{`BEGIN { x = 1.23456789; print sub(/z/, "a", x); printf "%.8f\n", x }`, "", "0\n1.23456789\n", "", ""},
	{`{ a[1] = $1; print gsub(/z/, "a", a[1]); print (a[1] < 2) }`, "10", "0\n0\n", "", ""},
	{`BEGIN { x = "1.2.3"; print gsub(/\./, ",", x); print x }`, "", "2\n1,2,3\n", "", ""},
	{`{ print gsub(/\./, ","); print $0 }`, "1.2.3", "2\n1,2,3\n", "", ""},
	{`{ print gsub(/[0-9]/, "(&)"); print $0 }`, "0123x. 42y", "6\n(0)(1)(2)(3)x. (4)(2)y\n", "", ""},
	{`{ print gsub(/[0-9]+/, "(&)"); print $0 }`, "0123x. 42y", "2\n(0123)x. (42)y\n", "", ""},
	{`{ print gsub(/[0-9]/, "\\&"); print $0 }`, "0123x. 42y", "6\n&&&&x. &&y\n", "", ""},
	{`{ print gsub(/[0-9]/, "\\z"); print $0 }`, "0123x. 42y", "6\n\\z\\z\\z\\zx. \\z\\zy\n", "", ""},
	{`{ print gsub("0", "x\\\\y"); print $0 }  # !awk !gawk -- our behaviour is per POSIX spec (gawk -P and mawk)`,
		"0", "1\nx\\y\n", "", ""},
	{`sub("", "\\e", FS)  # !awk !gawk`, "foo bar\nbaz buz\n", "",
		"invalid regex \"\\\\e \": error parsing regexp: invalid escape sequence: `\\e`", ""},
	// ensure leftmost-longest matching like other awks
	{`BEGIN { s = "#!a"; sub(/(#|#!)/, "", s); print s }`, "", "a\n", "", ""},

	{`BEGIN { print tolower("Foo BaR") }`, "", "foo bar\n", "", ""},
	{`BEGIN { print toupper("Foo BaR") }`, "", "FOO BAR\n", "", ""},
	{`
BEGIN {
    srand()
	srand(1)
	a = rand(); b = rand(); c = rand()
	srand(1)
	x = rand(); y = rand(); z = rand()
	print (a==b, b==c, x==y, y==z)
	print (a==x, b==y, c==z)
}
`, "", "0 0 0 0\n1 1 1\n", "", ""},
	{`BEGIN { s = srand(srand()); print (s > 1700000000) }`, "", "1\n", "", ""},
	{`
BEGIN {
	for (i = 0; i < 1000; i++) {
		if (rand() < 0.5) n++
	}
	print (n>400)
}
`, "", "1\n", "", ""},
	{`BEGIN { print system("echo foo"); print system("echo bar") }  # !fuzz`,
		"", "foo\n0\nbar\n0\n", "", ""},
	{`BEGIN { print system("exit 42") }  # !fuzz !posix`, "", "42\n", "", ""},
	{`BEGIN { system("cat") }`, "foo\nbar", "foo\nbar", "", ""},
	{`BEGIN { print system("exec /bin/kill -9 $$") } # !awk !posix !windows`, "", "265\n", "", ""},

	// Test bytes/unicode handling (GoAWK currently has char==byte, unlike Gawk).
	{`BEGIN { print match("food", "foo"), RSTART, RLENGTH } # !gawk`, "", "1 1 3\n", "", ""},
	{`BEGIN { print match("x food y", "fo"), RSTART, RLENGTH } # !gawk`, "", "3 3 2\n", "", ""},
	{`BEGIN { print match("x food y", "fox"), RSTART, RLENGTH } # !gawk`, "", "0 0 -1\n", "", ""},
	{`BEGIN { print match("x food y", /[fod]+/), RSTART, RLENGTH } # !gawk`, "", "3 3 4\n", "", ""},
	{`BEGIN { print match("絵 fööd y", /[föd]+/), RSTART, RLENGTH } # !gawk`, "", "5 5 6\n", "", ""},
	{`{ print length, length(), length("buzz"), length("") }  # !gawk`, "foo bar", "7 7 4 0\n", "", ""},
	{`BEGIN { print length("a"), length("絵") }  # !gawk`, "", "1 3\n", "", ""},
	{`BEGIN { print index("foo", "f"), index("foo0", 0), index("foo", "o"), index("foo", "x") }  # !gawk`, "", "1 4 2 0\n", "", ""},
	{`BEGIN { print index("föö", "f"), index("föö0", 0), index("föö", "ö"), index("föö", "x") }  # !gawk`, "", "1 6 2 0\n", "", ""},
	{`BEGIN { print substr("food", 1), substr("fööd", 1) }  # !gawk`, "", "food fööd\n", "", ""},
	{`BEGIN { print substr("food", 1, 2), substr("fööd", 1, 2) }  # !gawk`, "", "fo f\xc3\n", "", ""},
	{`BEGIN { print substr("food", 1, 4), substr("fööd", 1, 4) }  # !gawk`, "", "food fö\xc3\n", "", ""},
	{`BEGIN { print substr("food", 1, 8), substr("fööd", 1, 8) }  # !gawk`, "", "food fööd\n", "", ""},
	{`BEGIN { print substr("food", 2), substr("fööd", 2) }  # !gawk`, "", "ood ööd\n", "", ""},
	{`BEGIN { print substr("food", 2, 2), substr("fööd", 2, 2) }  # !gawk`, "", "oo ö\n", "", ""},
	{`BEGIN { print substr("food", 2, 3), substr("fööd", 2, 3) }  # !gawk`, "", "ood ö\xc3\n", "", ""},
	{`BEGIN { print substr("food", 2, 8), substr("fööd", 2, 8) }   # !gawk`, "", "ood ööd\n", "", ""},
	{`BEGIN { print substr("food", 0, 8), substr("fööd", 0, 8) }  # !gawk`, "", "food fööd\n", "", ""},
	{`BEGIN { print substr("food", -1, 8), substr("fööd", -1, 8) }  # !gawk`, "", "food fööd\n", "", ""},
	{`BEGIN { print substr("food", 5, 8), substr("fööd", 5, 8) }   # !gawk`, "", " \xb6d\n", "", ""},
	{`BEGIN { print substr("food", 2, -3), substr("fööd", 2, -3) }  # !gawk`, "", " \n", "", ""},

	// Conditional expressions parse and work correctly
	{`BEGIN { print 0?"t":"f" }`, "", "f\n", "", ""},
	{`BEGIN { print 1?"t":"f" }`, "", "t\n", "", ""},
	{`BEGIN { print (1+2)?"t":"f" }`, "", "t\n", "", ""},
	{`BEGIN { print (1+2?"t":"f") }`, "", "t\n", "", ""},
	{`BEGIN { print(1 ? x="t" : "f"); print x; }`, "", "t\nt\n", "", ""},

	// Locals vs globals, array params, and recursion
	{`
function f(loc) {
	glob += 1
	loc += 1
	loc = loc * 2
	print glob, loc
}
BEGIN {
	glob = 1
	loc = 42
	f(3)
	print loc
	f(4)
	print loc
}
`, "", "2 8\n42\n3 10\n42\n", "", ""},
	{`
function set(a, x, v) { a[x] = v }
function get(a, x) { return a[x] }
function get2(x, a) { return a[x] }
function get3(x, a, b) { b[0]; return a[x] }
BEGIN {
	a["x"] = 1
	set(b, "y", 2)
	for (k in a) print k, a[k]
	print "---"
	for (k in b) print k, b[k]
	print "---"
	print get(a, "x"), get(b, "y")
	print get2("x", a), get2("y", b)
	print get3("x", a), get2("y", b)
}
`, "", "x 1\n---\ny 2\n---\n1 2\n1 2\n1 2\n", "", ""},
	{`
function fib(n) {
	return n < 3 ? 1 : fib(n-2) + fib(n-1)
}
BEGIN {
	for (i = 1; i <= 7; i++) {
		printf "%d ", fib(i)
	}
}
`, "", "1 1 2 3 5 8 13 ", "", ""},
	{`
function f(a, x) { return a[x] }
function g(b, y) { f(b, y) }
BEGIN { c[1]=2; print f(c, 1); print g(c, 1) }
`, "", "2\n\n", "", ""},
	{`
function g(b, y) { return f(b, y) }
function f(a, x) { return a[x] }
BEGIN { c[1]=2; print f(c, 1); print g(c, 1) }
`, "", "2\n2\n", "", ""},
	{`
function h(b, y) { g(b, y) }
function g(b, y) { f(b, y) }
function f(a, x) { return a[x] }
BEGIN { c[1]=2; print f(c, 1); print g(c, 1) }
`, "", "2\n\n", "", ""},
	{`
function h(b, y) { return g(b, y) }
function g(b, y) { return f(b, y) }
function f(a, x) { return a[x] }
BEGIN { c[1]=2; print f(c, 1); print g(c, 1); print h(c, 1) }
`, "", "2\n2\n2\n", "", ""},
	{`
function get(a, x) { return a[x] }
BEGIN { a[1]=2; print get(a, x); print get(1, 2); }
# !awk - awk doesn't detect this
`, "", "", `parse error at 3:40: can't pass scalar 1 as array param`, "attempt to use scalar"},
	{`
function early() {
	print "x"
	return
	print "y"
}
BEGIN { early() }
`, "", "x\n", "", ""},
	{`BEGIN { return }`, "", "", "parse error at 1:9: return must be inside a function", "return"},
	{`function f() { printf "x" }; BEGIN { f() } `, "", "x", "", ""},
	{`BEGIN { arr[0]; f(arr) } function f(a) { printf "x" }`, "", "x", "", ""},
	{`function f(x) { 0 in _; f(_) }  BEGIN { f() }  # !awk !gawk`, "", "", `calling "f" exceeded maximum call depth of 1000`, ""},
	{`BEGIN { for (i=0; i<1001; i++) f(); print x }  function f() { x++ }`, "", "1001\n", "", ""},
	{`
function bar(y) { return y[1] }
function foo() { return bar(x) }
BEGIN { x[1] = 42; print foo() }
`, "", "42\n", "", ""},
	{`
function f1(x) { }
function f2(x, y) { return x[y] }
BEGIN { a[1]=2; f1(a); print f2(a, 1) }
`, "", "2\n", "", ""},
	{`BEGIN { arr[0]; f(arr) } function f(a) { print "x" }`, "", "x\n", "", ""},
	{`function add(a, b) { return a+b }  BEGIN { print add(1, 2), add(1), add() }`, "", "3 1 0\n", "", ""},
	{`function f1(A) {}  function f2(x, A) { x[0]; f1(a); f2(a) }`, "", "", "", ""}, // found via fuzzing

	// Type checking / resolver tests
	{`BEGIN { a[x]; a=42 }`, "", "", `parse error at 1:15: can't use array "a" as scalar`, "array"},
	{`BEGIN { s=42; s[x] }`, "", "", `parse error at 1:15: can't use scalar "s" as array`, "array"},
	{`function get(a, k) { return a[k] }  BEGIN { a = 42; print get(a, 1); }  # !awk - doesn't error in awk`,
		"", "", `parse error at 1:63: can't pass scalar "a" as array param`, "attempt to use scalar parameter `a' as an array"},
	{`function get(a, k) { return a+k } BEGIN { a[42]; print get(a, 1); }`,
		"", "", `parse error at 1:60: can't pass array "a" as scalar param`, "array"},
	{`{ f(z) }  function f(x) { print NR }`, "abc", "1\n", "", ""},
	{`function f() { f() }  BEGIN { f() }  # !awk !gawk`, "", "", `calling "f" exceeded maximum call depth of 1000`, ""},
	{`function f(x) { 0 in x }  BEGIN { f(FS) }  # !awk`, "", "", `parse error at 1:37: can't pass scalar "FS" as array param`, "attempt to use scalar parameter `x' as an array"},
	{`
function foo(x) { print "foo", x }
function bar(foo) { print "bar", foo }
BEGIN { foo(5); bar(10) }
# !posix
`, "", "foo 5\nbar 10\n", "", ""},
	{`
function foo(foo) { print "foo", foo }
function bar(foo) { print "bar", foo }
BEGIN { foo(5); bar(10) }
`, "", "", `parse error at 2:14: can't use function name as parameter name`, "function name"},
	{`function foo() { print foo }  BEGIN { foo() }`,
		"", "", `parse error at 1:24: global var "foo" can't also be a function`, "function"},
	{`function f(x) { print x, x(); }  BEGIN { f() }`, "", "", `parse error at 1:26: can't call local variable "x" as function`, "function"},
	{`function f(x) { print x } BEGIN { print f(1, 2) }  # !gawk`, // only a warning in Gawk
		"", "", `parse error at 1:41: "f" called with more arguments than declared`, ""},
	{`# mutually recursive functions
function f(n) { if (!n) return; print "f(" n ")"; g(n-1) }
function g(n) { if (!n) return; print "g(" n ")"; f(n-1) }
BEGIN { f(4) }
`, "", "f(4)\ng(3)\nf(2)\ng(1)\n", "", ""},
	{`
function f1(a) { f2(a) }
function f2(b) { f3(b) }
function f3(c) { f4(c) }
function f4(d) { f5(d) }
function f5(i) { i[1]=42 }
BEGIN { x[1]=3; f5(x); print x[1] }
`, "", "42\n", "", ""},
	{`
function f1(a) { f2(a) }
function f2(b) { f3(b) }
function f5(i) { i[1]++ }
function f4(d) { f5(d) }
function f3(c) { f4(c) }
BEGIN { x[1]=3; f5(x); print x[1] }
`, "", "4\n", "", ""},
	{`
function f1(a) { if (0) f5(z1); f2(a) }
function f2(b) { if (0) f4(z2); f3(b) }
function f3(c) { if (0) f3(z3); f4(c) }
function f4(d) { if (0) f2(z4); f5(d) }
function f5(i) { if (0) f1(z5); i[1]=42 }
BEGIN { x[1]=3; f5(x); print x[1] }
`, "", "42\n", "", ""},

	// Redirected I/O
	{`BEGIN { getline x; print x }`, "foo", "foo\n", "", ""},
	{`function f(x) { getline x; print x }  BEGIN { f(); print x }`, "foo", "foo\n\n", "", ""},
	{`BEGIN { getline SUBSEP; print SUBSEP }`, "foo", "foo\n", "", ""},
	{`BEGIN { getline a[1]; print a[1] }`, "foo", "foo\n", "", ""},
	{`BEGIN { getline $1; print $1 }`, "foo", "foo\n", "", ""},
	{`BEGIN { "echo foo" | getline a[1]; print a[1] }`, "", "foo\n", "", ""},
	{`BEGIN { "echo foo" | getline $1; print $1 }`, "", "foo\n", "", ""},
	{`BEGIN { $0 = "a b c"; x = 5 + ("echo foo" | getline $2); print x, $0, NF }`, "", "6 a foo c 3\n", "", ""},
	{`BEGIN { "echo foo" | getline $1e20 }  # !darwin-gawk - gawk on macOS behaves differently`, "", "", "field index too large: " + strconv.Itoa(math.MaxInt), "access field"},
	{`BEGIN { print "foo" |"sort"; print "bar" |"sort" }  # !fuzz`, "", "bar\nfoo\n", "", ""},
	{`BEGIN { "cat" | getline; print }  # !fuzz`, "bar", "bar\n", "", ""},
	{`BEGIN { print getline x < "/no/such/file" }  # !fuzz`, "", "-1\n", "", ""},
	{`BEGIN { print getline "z"; print $0 }`, "foo", "1z\nfoo\n", "", ""},
	{`BEGIN { print getline x+1; print x }`, "foo", "2\nfoo\n", "", ""},
	{`BEGIN { print getline (x+1); print $0 }`, "foo", "11\nfoo\n", "", ""},
	{`BEGIN { print getline foo(); print $0 } function foo() { print "z" }`, "foo", "z\n1\nfoo\n", "", ""},
	{`BEGIN { print("echo foo" | getline x+1); print x }`, "", "2\nfoo\n", "", ""},
	{`BEGIN { print("echo foo" | getline $0+1); print }`, "", "2\nfoo\n", "", ""},
	{`BEGIN { print("echo foo" | getline ($0+1)); print }`, "", "11\nfoo\n", "", ""},
	{`BEGIN { print("echo foo" | getline foo()); print } function foo() { print "z" }`, "", "z\n1\nfoo\n", "", ""},
	{`BEGIN {
	print "foo" >"out"
	print close("out")
	print "bar" >"out"
	print close("out")
	getline <"out"
	print $0
	print close("out")
	print close("out")
}`, "", "0\n0\nbar\n0\n-1\n", "", ""},
	{`BEGIN {
	print "foo" >"out"
	print "bar" >"out"
	print close("out")
	getline <"out"
	print $0
	print close("out")
	getline <"out"
	print $0
	print close("out")
	print close("out")
}`, "", "0\nfoo\n0\nfoo\n0\n-1\n", "", ""},
	{`BEGIN { print close("nothing") }`, "", "-1\n", "", ""},
	{`BEGIN {
	print "foo">"out"
	close("out")
	print "bar">>"out"
	close("out")
	getline <"out"
	print $0
	getline <"out"
	print $0
}`, "", "foo\nbar\n", "", ""},
	{`BEGIN { print "x" | "cat"; close("cat"); print "y" }`, "", "x\ny\n", "", ""},
	{`BEGIN { print 1 ? 2 : 3 | "cat"; close("cat"); print "y" }`, "", "2\ny\n", "", ""},
	{`BEGIN { print 0 ? 1 : 0 ? 2 : 3 | "cat"; close("cat"); print "y" }`, "", "3\ny\n", "", ""},
	{`BEGIN { printf "%s\n", 0 ? 2 : 3 | "cat"; close("cat"); print "y" }`, "", "3\ny\n", "", ""},
	{`BEGIN { print "x", 0 ? 2 : 3 >"out"; close("out"); getline line <"out"; print line }`, "", "x 3\n", "", ""},
	{`BEGIN { print (0 ? 2 : 3 > 1) }`, "", "1\n", "", ""},
	{`BEGIN { print 0 ? 2 : x = 3; print x }`, "", "3\n3\n", "", ""},

	// Ensure data returned by getline (in various forms) is treated as numeric string
	{`BEGIN { getline; print($0==0) }`, "0.0", "1\n", "", ""},
	{`BEGIN { getline x; print(x==0) }`, "0.0", "1\n", "", ""},
	{`BEGIN { "echo 0.0" | getline; print($0==0) }`, "", "1\n", "", ""},
	{`BEGIN { "echo 0.0" | getline x; print(x==0) }`, "", "1\n", "", ""},

	// Redirected I/O errors (we give explicit errors, awk and gawk don't)
	{`BEGIN { print >"out"; getline <"out" }  # !awk !gawk`, "", "", "can't read from writer stream", ""},
	{`BEGIN { print |"out"; getline <"out" }  # !awk !gawk`, "", "", "can't read from writer stream", ""},
	{`BEGIN { print >"out"; close("out"); getline <"out"; print >"out" }  # !awk !gawk`, "", "", "can't write to reader stream", ""},
	{`BEGIN { print >"out"; close("out"); getline <"out"; print |"out" }  # !awk !gawk`, "", "", "can't write to reader stream", ""},

	// Errors closing a file are reported, even when the write only fails at the final flush
	{`BEGIN { print "x" >"/dev/full" }  # !windows !darwin`, "", "error closing \"/dev/full\": write /dev/full: no space left on device\n", "", "No space left on device"},
	{`BEGIN { print "x" >"/dev/full"; close("/dev/full") }  # !windows !darwin`, "", "error closing \"/dev/full\": write /dev/full: no space left on device\n", "", "No space left on device"},

	// The value of close() on a pipe emulates gawk behavior. Results are identical for both
	// input and output. Windows does not do POSIX signals. Windows gawk uses cmd.exe, not sh.exe.
	{`BEGIN { cmd="read FOO; exit 9"; print "" |cmd; print close(cmd) } # !awk !posix !windows-gawk`, "", "9\n", "", ""},
	{`BEGIN { cmd="read FOO; exec /bin/kill -9 $$"; print "" |cmd; print close(cmd) } # !awk !posix !windows`, "", "265\n", "", ""},
	{`BEGIN { cmd="exit 9"; cmd |getline; print close(cmd) } # !awk !posix`, "", "9\n", "", ""},
	{`BEGIN { cmd="exec /bin/kill -9 $$"; cmd |getline; print close(cmd) } # !awk !posix !windows`, "", "265\n", "", ""},

	// Redirecting to or from a filename of "-" means write to stdout or read from stdin
	{`BEGIN { print getline x < "-"; print x }`, "a\nb\n", "1\na\n", "", ""},
	{`{ print $0; print getline x <"-"; print x }`, "one\ntwo\n", "one\n0\n\ntwo\n0\n\n", "", ""},
	{`BEGIN { print "x" >"-"; print "y" >"-" }`, "", "x\ny\n", "", ""},

	// A nested expression (parens, call args, subscript) before ">" in a
	// print argument must not stop ">" being parsed as a redirect.
	// (Skip Gawk on Windows, as /dev/stdout doesn't exist there.)
	{`function f(x) { return x }  BEGIN { print f(3) >"/dev/stdout" }  # !windows-gawk`, "", "3\n", "", ""},
	{`BEGIN { print (3) >"/dev/stdout" }  # !windows-gawk`, "", "3\n", "", ""},
	{`BEGIN { print (1>2) >"/dev/stdout" }  # !windows-gawk`, "", "0\n", "", ""},
	{`BEGIN { print (1) 2 >"/dev/stdout" }  # !windows-gawk`, "", "12\n", "", ""},
	{`BEGIN { a[1]=3; print a[1] >"/dev/stdout" }  # !windows-gawk`, "", "3\n", "", ""},
	{`BEGIN { print substr("abc", 2) >"/dev/stdout" }  # !windows-gawk`, "", "bc\n", "", ""},
	{`BEGIN { printf "%d\n", length("abc") >"/dev/stdout" }  # !windows-gawk`, "", "3\n", "", ""},
	{`BEGIN { print 1, (2), 3 >"/dev/stdout" }  # !windows-gawk`, "", "1 2 3\n", "", ""},

	// fflush() function - tests parsing and some edge cases, but not
	// actual flushing behavior (that's partially tested in TestFlushes).
	{`BEGIN { print fflush(); print fflush("") }`, "", "0\n0\n", "", ""},
	{`BEGIN { print "x"; print fflush(); print "y"; print fflush("") }`, "", "x\n0\ny\n0\n", "", ""},
	{`BEGIN { print "x" >"out"; print fflush("out"); print "y"; print fflush("") }  # !fuzz`, "", "0\ny\n0\n", "", ""},
	{`BEGIN { print fflush("x") }  # !gawk`, "", "error flushing \"x\": not an output file or pipe\n-1\n", "", ""},
	{`BEGIN { "cat" | getline; print fflush("cat") }  # !gawk !fuzz`, "", "error flushing \"cat\": not an output file or pipe\n-1\n", "", ""},

	// Greater than operator requires parentheses in print statement,
	// otherwise it's a redirection directive
	{`BEGIN { print "x" > "out" }  # !fuzz`, "", "", "", ""},
	{`BEGIN { printf "x" > "out" }  # !fuzz`, "", "", "", ""},
	{`BEGIN { print("x" > "out") }`, "", "1\n", "", ""},
	{`BEGIN { printf("x" > "out") }`, "", "1", "", ""},

	// Semicolon is allowed as item terminator
	{"function f(){} ; 0", "", "", "", ""}, // after function
	{"{}             ; 0", "", "", "", ""}, // after action
	{"1              ; 0", "", "", "", ""}, // after normal pattern without action
	// also after the last item
	{"function f(){} ;  ", "", "", "", ""},
	{"{}             ;  ", "", "", "", ""},
	{"1              ;  ", "", "", "", ""},

	// Extra semicolons are allowed in blocks
	{`BEGIN {;}`, "", "", "", ""},
	{`BEGIN { while (0) {;;} }`, "", "", "", ""},

	// Grammar should allow blocks wherever statements are allowed
	{`BEGIN { if (1) printf "x"; else printf "y" }`, "", "x", "", ""},
	{`BEGIN { printf "x"; { printf "y"; printf "z" } }`, "", "xyz", "", ""},

	// Backslash line continuation
	{"BEGIN { print 1,\\\n 2 }", "", "1 2\n", "", ""},
	{"BEGIN { print 1,\\\r\n 2 }", "", "1 2\n", "", ""},

	// Ensure syntax errors result in errors
	{`{ $1 = substr($1, 1, 3) print $1 }`, "", "", "parse error at 1:25: expected ; or newline between statements", "syntax error"},
	{`BEGIN { 1 + 1 - | }`, "", "", `parse error at 1:17: expected expression instead of |`, "syntax"},
	{`BEGIN { | }`, "", "", `parse error at 1:9: expected expression instead of |`, "syntax"},
	{`BEGIN { f() }`, "", "", `parse error at 1:9: undefined function "f"`, "defined"},
	{`function f() {} function f() {} BEGIN { }`, "", "", `parse error at 1:26: function "f" already defined`, "define"},
	{`BEGIN { print (1,2),(3,4) }`, "", "", "parse error at 1:15: unexpected comma-separated expression", "syntax"},
	{`BEGIN { print (1,2,(3,4),(5,6)) }`, "", "", "parse error at 1:20: unexpected comma-separated expression", "syntax"},
	{"BEGIN { print 1,\\2 }", "", "1 2\n", `parse error at 1:18: expected \n after \ line continuation`, "backslash not last character on line"},
	{`BEGIN { print . }`, "", "", "parse error at 1:16: expected digits", "syntax"},
	{`BEGIN { print "foo }`, "", "", "parse error at 1:21: didn't find end quote in string", "unterminated string"},
	{"BEGIN { print \"foo\n\"}", "", "", "parse error at 1:19: can't have newline in string", "unterminated string"},
	{`/foo`, "", "", "parse error at 1:5: didn't find end slash in regex", "unterminated regexp"},
	{"/foo\n", "", "", "parse error at 1:5: can't have newline in regex", "unterminated regexp"},
	{`BEGIN { print "\x" }  # !gawk`, "", "", "parse error at 1:18: 1 or 2 hex digits expected", ""},
	{`BEGIN { print 1&*2 }`, "", "", "parse error at 1:17: unexpected char after '&'", "syntax"},
	{"BEGIN { ` }", "", "", "parse error at 1:9: unexpected char", "invalid char"},
	{"BEGIN { ++3 }", "", "", "parse error at 1:11: expected lvalue after ++", "syntax"},
	{"BEGIN { ($i)++ }", "", "", "parse error at 1:16: expected lvalue after ++", "syntax"},
	{"BEGIN { rand() = 1 }", "", "", "parse error at 1:9: expected lvalue before =", "syntax"},
	{"BEGIN { 1 && rand()=1 }", "", "", "parse error at 1:9: expected lvalue before =", "syntax"},
	{"{ break }", "", "", "parse error at 1:3: break must be inside a loop body", "not allowed"},
	{"{ continue }", "", "", "parse error at 1:3: continue must be inside a loop body", "continue"},
	{`{ sub(/x/, "y", 42) }  # !gawk`, "", "", "parse error at 1:17: 3rd arg to sub/gsub must be lvalue", ""},
	{"{ a[] }", "", "", "parse error at 1:5: expected expression instead of ]", "syntax"},

	// Hex floating point and other number conversions
	{`{ print $1+0 }  # +posix`, `
0x0
0X10
0x1234567890
0xabcdef
0xABCDEF
-0xa
+0XA
0xf.f
0xf.fp10
0xf.fp-10
0x.f
0xf.
0x.
`[1:], `
0
16
78187493520
11259375
11259375
-10
10
15.9375
16320
0.015564
0.9375
15
0
`[1:], "", ""},
	{`BEGIN { print int("0x22"), int("-0xa"), int("0xffz"), int("022"), int("-022") }  # +posix`, "",
		"34 -10 255 22 -22\n", "", ""},
	{`{ print $1, $2+0 }  # !gawk`, `
1 nan
2 NAN
3 nanny
4 +nan
5 -nan
6 na
7 +na
8 inf
9 INF
10 infamous
11 infinity
12 +inf
13 -inf
14 in
15 +in
`[1:], `
1 nan
2 nan
3 nan
4 nan
5 nan
6 0
7 0
8 inf
9 inf
10 inf
11 inf
12 inf
13 -inf
14 0
15 0
`[1:], "", ""},
	{`{ printf "%s < %s == %d\n", $1, $2, $1<$2 }  # +posix`, `
10 2
0x10 0x2
+nan +nan
-0x10 +0x2
-0x10.0p0 +0x2.0p0
`[1:], `
10 < 2 == 0
0x10 < 0x2 == 0
+nan < +nan == 0
-0x10 < +0x2 == 1
-0x10.0p0 < +0x2.0p0 == 1
`[1:], "", ""},
	{`{ print !$1 }  # +posix`, "0x0\n0x0.0p0\n0x1\n0x0.01\n", "1\n1\n0\n0\n", "", ""},
	{`{ print 2 == $1 }  # +posix`, "0x1p1\n0x1P1\n", "1\n1\n", "", ""},
	{`{ print $1<$2 }`, "1_0 2", "1\n", "", ""},
	// Only ASCII whitespace is allowed around numeric strings (RS=";" to allow \n)
	{`BEGIN { RS=";" } { print ($0 == 1), $0+0 }`, " \t\n\v\f\r1 \t\n\v\f\r", "1 1\n", "", ""},
	{`BEGIN { RS=";" } { print ($0 == 1), $0+0 }`, "\u00a01", "0 0\n", "", ""},
	{`BEGIN { RS=";" } { print ($0 == 1), $0+0 }`, "1\u00a0", "0 1\n", "", ""},
}

// Flags parses the "skip flags" in it.src's first comment and returns them as
// a map. An enable flag ("# +flag") appears as {"flag": true} in the map, and
// a disable flag ("# !flag") appears as {"flag": false} in the map.
func (it interpTest) Flags() map[string]bool {
	flags := make(map[string]bool)
	i := strings.Index(it.src, "#")
	if i < 0 {
		return flags
	}
	for _, field := range strings.Fields(it.src[i+1:]) {
		switch {
		case len(field) <= 1:
			continue
		case field[0] == '!':
			flags[field[1:]] = false
		case field[0] == '+':
			flags[field[1:]] = true
		}
	}
	return flags
}

func TestInterp(t *testing.T) {
	// Ensure very long lines work (> 64KB)
	longLine := strings.Repeat("x", 70000)
	tests := append(interpTests,
		interpTest{`{ print length() }`, longLine, fmt.Sprintf("%d\n", len(longLine)), "", ""},
	)

	for _, test := range tests {
		testName := test.src
		if len(testName) > 70 {
			testName = testName[:70]
		}
		flags := test.Flags()
		// "!windows", "!darwin", and so on skip the test on that OS
		f, ok := flags[runtime.GOOS]
		skipOS := !f && ok

		// Run it through external awk program first
		if awkExe != "" {
			runAWK := func(t *testing.T, posix bool) {
				if skipOS {
					t.Skipf("skipping on %s", runtime.GOOS)
				}

				var f, ok bool
				if f, ok = flags[awkExe]; !f && ok {
					t.Skipf("skipping under %s", awkExe)
				}
				if f, ok = flags[runtime.GOOS+"-"+awkExe]; !f && ok {
					t.Skipf("skipping on %s under %s", runtime.GOOS, awkExe)
				}
				if f, ok = flags["posix"]; posix && !f && ok {
					t.Skipf("skipping in --posix mode")
				}
				if !posix && f {
					t.Skip("skipping in non-posix mode")
				}

				var args []string
				if posix {
					args = append(args, "--posix")
				}
				args = append(args, test.src, "-")
				cmd := exec.Command(awkExe, args...)
				if runtime.GOOS == "darwin" {
					cmd.Env = []string{"LC_ALL=en_US.UTF-8"}
				} else if runtime.GOOS != "windows" {
					cmd.Env = []string{"LC_ALL=C.UTF-8"}
				}
				if test.in != "" {
					cmd.Stdin = strings.NewReader(test.in)
				}
				// Only stdout is compared, so warnings on stderr (such as
				// newer Gawk's "bad `CONVFMT' specification") don't matter.
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				err := cmd.Run()
				if err != nil {
					if test.awkErr != "" {
						if strings.Contains(stderr.String(), test.awkErr) {
							return
						}
						t.Fatalf("expected error %q, got:\n%s", test.awkErr, stderr.String())
					} else {
						t.Fatalf("error running %s: %v:\n%s", awkExe, err, stderr.String())
					}
				}
				if test.awkErr != "" {
					t.Fatalf(`expected error %q, got ""`, test.awkErr)
				}
				normalized := normalizeNewlines(stdout.String())
				if normalized != test.out {
					t.Fatalf("expected/got:\n%q\n%q", test.out, normalized)
				}
			}
			t.Run("awk_"+testName, func(t *testing.T) {
				runAWK(t, false)
			})
			if strings.Contains(awkExe, "gawk") {
				t.Run("awkposix_"+testName, func(t *testing.T) {
					runAWK(t, true)
				})
			}
		}

		// Then test it in GoAWK
		t.Run(testName, func(t *testing.T) {
			if skipOS {
				t.Skipf("skipping on %s", runtime.GOOS)
			}
			testGoAWK(t, test.src, test.in, test.out, test.err, nil, nil)
		})
	}
	_ = os.Remove("out")
}

func testGoAWKBase(
	t *testing.T, src, in, out, errStr string,
	funcs map[string]any,
	configure func(config *interp.Config),
	transformFn func(string) string,
) {
	parserConfig := &parser.ParserConfig{
		Funcs: funcs,
	}
	prog, err := parser.ParseProgram([]byte(src), parserConfig)
	if err != nil {
		if errStr != "" {
			if err.Error() == errStr {
				return
			}
			t.Fatalf("expected error %q, got %q", errStr, err.Error())
		}
		t.Fatal(err)
	}

	// Test that disassembler at least doesn't panic or return an error.
	err = prog.Disassemble(io.Discard)
	if err != nil {
		t.Fatalf("disassembler returned an error: %v", err)
	}

	outBuf := &bytes.Buffer{}
	config := &interp.Config{
		Stdin:  strings.NewReader(in),
		Output: outBuf,
		Error:  outBuf,
		Vars:   []string{"_var", "42"},
		Funcs:  funcs,
	}
	if configure != nil {
		configure(config)
	}
	status, err := interp.ExecProgram(prog, config)
	if err != nil {
		if errStr != "" {
			if err.Error() == errStr {
				return
			}
			t.Fatalf("expected error %q, got %q", errStr, err.Error())
		}
		t.Fatal(err)
	}
	if errStr != "" {
		t.Fatalf(`expected error %q, got ""`, errStr)
	}
	normalized := transformFn(outBuf.String())
	if normalized != out {
		t.Fatalf("expected/got:\n%q\n%q", out, normalized)
	}
	if status != 0 {
		t.Fatalf("expected status 0, got %d", status)
	}
}

func testGoAWK(
	t *testing.T, src, in, out, errStr string,
	funcs map[string]any, configure func(config *interp.Config),
) {
	testGoAWKBase(t, src, in, out, errStr, funcs, configure, normalizeNewlines)
}

func testGoAWKRaw(
	t *testing.T, src, in, out, errStr string,
	funcs map[string]any, configure func(config *interp.Config),
) {
	rawdata := func(s string) string { return s }
	testGoAWKBase(t, src, in, out, errStr, funcs, configure, rawdata)
}

func TestNative(t *testing.T) {
	tests := []struct {
		src   string
		in    string
		out   string
		err   string
		funcs map[string]any
	}{
		{`BEGIN { print foo() }`, "", "", `parse error at 1:15: undefined function "foo"`,
			nil},
		{`BEGIN { print foo() }`, "", "\n", "",
			map[string]any{
				"foo": func() {},
			}},
		{`BEGIN { print foo() }`, "", "FOO\n", "",
			map[string]any{
				"foo": func() string { return "FOO" },
			}},
		{`BEGIN { print foo() }`, "", "BYTES\n", "",
			map[string]any{
				"foo": func() []byte { return []byte("BYTES") },
			}},
		{`BEGIN { print repeat("xy", 5) }`, "", "xyxyxyxyxy\n", "",
			map[string]any{
				"repeat": strings.Repeat,
			}},
		{`BEGIN { print repeat("xy", 5) }`, "", "xyxyxyxyxy\n", "",
			map[string]any{
				"repeat": strings.Repeat,
			}},
		{`
BEGIN {
	print r0()
	print r1(), r1(5)
	print r2(), r2(5)
}`, "", "\n0 25\n0 25\n", "",
			map[string]any{
				"r0": func() {},
				"r1": func(n int) int { return n * n },
				"r2": func(n int) (int, error) {
					return n * n, nil
				},
			}},
		{`
BEGIN {
	print r2()
}`, "", "", "NATIVE ERROR",
			map[string]any{
				"r2": func(n int) (int, error) {
					return n * n, fmt.Errorf("NATIVE ERROR")
				},
			}},
		{`
BEGIN {
	print
	print bool(), bool(0), bool(1), bool(""), bool("0"), bool("x")
	print i(), i(42), i(-5), i(3.75), i(-3.75)
	print i8(), i8(42), i8(-5.6), i8(127), i8(-128)
	print i16(), i16(42), i16(-5.6), i16(32767), i16(-32768)
	print i32(), i32(42), i32(-5.6), i32(2147483647), i32(-2147483648)
	print i64(), i64(42), i64(-5.6), i64(2147483647000), i64(-2147483647000)
	print u(), u(42), u(0), u(1)
	print u8(), u8(42), u8(-5.6), u8(127), u8(128), u8(255)
	print u16(), u16(42), u16(-1), u16(65535)
	print u32(), u32(42), u32(-1), u32(4294967295)
	print u64(), u64(42), u64(1), u64(4294967296), u64(2147483647000)
	print s() "." s("") "." s("Foo bar") "." s(1234)
	print b() "." b("") "." b("Foo bar") "." b(1234)
}`, "", `
0 0 1 0 1 1
0 42 -5 3 -3
0 42 -5 127 -128
0 42 -5 32767 -32768
0 42 -5 2147483647 -2147483648
0 42 -5 2147483647000 -2147483647000
0 42 0 1
0 42 251 127 128 255
0 42 65535 65535
0 42 4294967295 4294967295
0 42 1 4294967296 2147483647000
..Foo bar.1234
..Foo bar.1234
`, "",
			map[string]any{
				"bool": func(b bool) bool { return b },
				"i":    func(n int) int { return n },
				"i8":   func(n int8) int8 { return n },
				"i16":  func(n int16) int16 { return n },
				"i32":  func(n int32) int32 { return n },
				"i64":  func(n int64) int64 { return n },
				"u":    func(n uint) uint { return n },
				"u8":   func(n uint8) uint8 { return n },
				"u16":  func(n uint16) uint16 { return n },
				"u32":  func(n uint32) uint32 { return n },
				"u64":  func(n uint64) uint64 { return n },
				"b":    func(b []byte) []byte { return b },
				"s":    func(s string) string { return s },
			}},
		{`
BEGIN {
	print
	print sum(), sum(1), sum(2, 3), sum(4, 5, 6, 7, 8)
	print fmt_ints()
	print fmt_ints("%5d")
	print fmt_ints("%5d", 123)
	print fmt_ints("%d %d", 123, 456)
	print fmt_ints("%d %d %d", 123, 456, 789)
}`, "", `
0 1 5 30

%!d(MISSING)
  123
123 456
123 456 789
`, "",
			map[string]any{
				"sum": func(args ...int) int {
					sum := 0
					for _, a := range args {
						sum += a
					}
					return sum
				},
				"fmt_ints": func(s string, args ...int) string {
					fmtArgs := make([]any, len(args))
					for i, a := range args {
						fmtArgs[i] = a
					}
					return fmt.Sprintf(s, fmtArgs...)
				},
			}},
		{`BEGIN { 0 }`, "", "", `native function "f" is not a function`,
			map[string]any{
				"f": 0,
			}},
		{`BEGIN { 1 }`, "", "", `native function "g" param 0 is not int or string`,
			map[string]any{
				"g": func(s complex64) {},
			}},
		{`BEGIN { 2 }`, "", "", `native function "g" param 2 is not int or string`,
			map[string]any{
				"g": func(x, y int, s []int, t string) {},
			}},
		{`BEGIN { 3 }`, "", "", `native function "h" param 0 is not int or string`,
			map[string]any{
				"h": func(a ...map[string]int) {},
			}},
		{`BEGIN { 4 }`, "", "", `native function "h" param 1 is not int or string`,
			map[string]any{
				"h": func(x int, a ...complex64) {},
			}},
		{`BEGIN { 5 }`, "", "", `native function "r" return value is not int or string`,
			map[string]any{
				"r": func() map[string]int { return nil },
			}},
		{`BEGIN { 6 }`, "", "", `native function "r" first return value is not int or string`,
			map[string]any{
				"r": func() (map[string]int, error) { return nil, nil },
			}},
		{`BEGIN { 7 }`, "", "", `native function "r" second return value is not an error`,
			map[string]any{
				"r": func() (int, int) { return 0, 0 },
			}},
		{`BEGIN { 8 }`, "", "", `native function "r" returns more than two values`,
			map[string]any{
				"r": func() (int, int, int) { return 0, 0, 0 },
			}},
		{`BEGIN { print f(), f(1, 2) }`, "", "", `parse error at 1:20: "f" called with more arguments than declared`,
			map[string]any{
				"f": func(n int) {},
			}},
		{`BEGIN { print split("x y", a) }`, "", "", `can't use keyword "split" as native function name`,
			map[string]any{
				"split": func() {},
			}},
		{`
function foo(n) { return n * 2 }
BEGIN { print foo(42) }
`, "", "84\n", "", map[string]any{
			"foo": func(n int) int { return n / 2 },
		}},
		{`BEGIN { x=3; print foo(x) }`, "", "9\n", ``,
			map[string]any{
				"foo": func(n int) int { return n * n },
			}},
		{`
function bar(n) { return foo(n) }
BEGIN { x=4; y=5; print foo(x), bar(y) }
`, "", "16 25\n", ``,
			map[string]any{
				"foo": func(n int) int { return n * n },
			}},
		{`BEGIN { a["x"]=1; print foo(a) }`, "", "",
			`parse error at 1:29: can't use array "a" as scalar`,
			map[string]any{
				"foo": func(n int) int { return n * n },
			}},
		{`BEGIN { print foo(a); a["x"]=1 }`, "", "",
			`parse error at 1:23: can't use scalar "a" as array`,
			map[string]any{
				"foo": func(n int) int { return n * n },
			}},
		{`BEGIN { x["x"]=1; print f(x) }  function f(a) { return foo(a) }`, "", "",
			`parse error at 1:27: can't pass array "x" as scalar param`,
			map[string]any{
				"foo": func(n int) int { return n * n },
			}},
		{`function f(a) { return foo(a) }  BEGIN { x["x"]=1; print f(x) }`, "", "",
			`parse error at 1:60: can't pass array "x" as scalar param`,
			map[string]any{
				"foo": func(n int) int { return n * n },
			}},
		{`BEGIN { x["x"]=1; print f(x["x"]) }  function f(a) { return foo(a) }`, "", "1\n", "",
			map[string]any{
				"foo": func(n int) int { return n * n },
			}},
		{`BEGIN { print add(1, add(2, 3)) }`, "", "6\n", "",
			map[string]any{
				"add": func(a, b float64) float64 { return a + b },
			}},
		{`BEGIN { print add(1, add(2, 3)) }`, "", "6\n", "",
			map[string]any{
				"add": func(a, b float32) float32 { return a + b },
			}},
		{`BEGIN { print foo(x) }`, "", "0\n", "",
			map[string]any{
				"foo": func(i int) int { return i },
			}},
		{`BEGIN { print foo(_var) }`, "", "42\n", "",
			map[string]any{
				"foo": func(i int) int { return i },
			}},
		{`function foo(y) { return y/2 }  BEGIN { print foo(_var) }`, "", "21\n", "",
			map[string]any{
				"foo": func(i int) int { return i },
			}},
	}
	for _, test := range tests {
		testName := test.src
		if len(testName) > 70 {
			testName = testName[:70]
		}
		t.Run(testName, func(t *testing.T) {
			testGoAWK(t, test.src, test.in, test.out, test.err, test.funcs, nil)
		})
	}
}

func TestNativeNamedTypes(t *testing.T) {
	type count int
	type label string
	type enabled bool
	type ratio float64
	type octet uint8
	type data []byte

	tests := []struct {
		name string
		src  string
		out  string
		fn   any
	}{
		{"integer", `BEGIN { print f(42) }`, "42\n", func(n count) count { return n }},
		{"string", `BEGIN { print f("hello") }`, "hello\n", func(s label) label { return s }},
		{"boolean", `BEGIN { print f(1) }`, "1\n", func(b enabled) enabled { return b }},
		{"float", `BEGIN { print f(1.5) }`, "1.5\n", func(n ratio) ratio { return n }},
		{"byte", `BEGIN { print f(255) }`, "255\n", func(n octet) octet { return n }},
		{"byte slice", `BEGIN { print f("hello") }`, "hello\n", func(b data) data { return b }},
		{"named byte elements", `BEGIN { print f("hello") }`, "hello\n", func(b []octet) []octet { return b }},
		{"returned byte slice", `BEGIN { print f() }`, "hello\n", func() data { return data("hello") }},
		{"default argument", `BEGIN { print f() }`, "0\n", func(n count) count { return n }},
		{"variadic", `BEGIN { print f(1, 2, 3) }`, "6\n", func(ns ...count) count {
			var total count
			for _, n := range ns {
				total += n
			}
			return total
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testGoAWK(t, test.src, "", test.out, "", map[string]any{"f": test.fn}, nil)
		})
	}
}

func TestSafeMode(t *testing.T) {
	tests := []struct {
		src  string
		in   string
		out  string
		err  string
		args []string
	}{
		{`BEGIN { print "hi" >"out" }`, "", "", "can't write to file due to NoFileWrites", nil},
		{`BEGIN { print "hi" >>"out" }`, "", "", "can't write to file due to NoFileWrites", nil},
		{`BEGIN { print "hi" |"sort" }`, "", "", "can't write to pipe due to NoExec", nil},
		{`BEGIN { getline <"in" }`, "", "", "can't read from file due to NoFileReads", nil},
		{`$0  # no files`, "1\n2\n", "1\n2\n", "", nil},
		{`$0  # files`, "1\n2\n", "1\n2\n", "can't read from file due to NoFileReads", []string{"f1"}},
		{`BEGIN { "echo foo" |getline }`, "", "", "can't read from pipe due to NoExec", nil},
		{`BEGIN { system("echo foo") }`, "", "", "can't call system() due to NoExec", nil},
	}
	for _, test := range tests {
		testName := test.src
		if len(testName) > 70 {
			testName = testName[:70]
		}
		t.Run(testName, func(t *testing.T) {
			testGoAWK(t, test.src, test.in, test.out, test.err, nil, func(config *interp.Config) {
				config.Args = test.args
				config.NoExec = true
				config.NoFileWrites = true
				config.NoFileReads = true
			})
		})
	}
}

func TestConfigVarsCorrect(t *testing.T) {
	prog, err := parser.ParseProgram([]byte(`BEGIN { print x }`), nil)
	if err != nil {
		t.Fatalf("error parsing: %v", err)
	}
	config := &interp.Config{
		Stdin:  strings.NewReader(""),
		Output: &bytes.Buffer{},
		Error:  io.Discard,
		Vars:   []string{"FS"},
	}
	_, err = interp.ExecProgram(prog, config)
	expected := "length of config.Vars must be a multiple of 2, not 1"
	if err == nil || err.Error() != expected {
		t.Fatalf("expected error %q, got: %v", expected, err)
	}
}

// Test printf against Gawk with every combination of flags, and a range of
// widths, precisions, conversions, and values.
func TestPrintfMatchesGawk(t *testing.T) {
	if !strings.Contains(awkExe, "gawk") || runtime.GOOS == "windows" {
		// Windows Gawk formats some things differently, such as using three
		// digits for the %e exponent.
		t.Skip("only run with Gawk, and not on Windows")
	}

	flags := []string{"-", "+", " ", "#", "0"}
	var flagSets []string
	for mask := 0; mask < 1<<len(flags); mask++ {
		var s string
		for i, flag := range flags {
			if mask&(1<<i) != 0 {
				s += flag
			}
		}
		flagSets = append(flagSets, s)
	}
	widths := []string{"", "1", "8"}
	precs := []string{"", ".", ".1", ".3", ".10"}
	// Not included: fractions between -1 and 1 for the integer conversions
	// (Gawk checks for zero before truncating them, unlike C, so "%.0d" of 0.5
	// gives "0" instead of ""), and values whose rounding increases the
	// exponent with "%#g" (a glibc bug: see the "%#g" test in interpTests).
	ints := []string{"0", "1", "-1", "42", "-42", "3.99", "-3.99", "255", "123456789", "1e15+0.3", "-0.0"}
	floats := append(ints, "0.5", "2.5", "0.000123456", "1e-5", "1e100", "-1e-100", "100000", "1e6", "9.9999995")
	strs := []string{`""`, `"a"`, `"hello"`, `"12abc"`, `65`, `97.9`}

	var src strings.Builder
	src.WriteString("BEGIN {\n")
	for _, verb := range "diouxXeEfFgGcs" {
		values := floats
		switch verb {
		case 'd', 'i', 'o', 'u', 'x', 'X':
			values = ints
		case 'c', 's':
			values = strs
		}
		for _, flagSet := range flagSets {
			for _, width := range widths {
				for _, prec := range precs {
					format := "%" + flagSet + width + prec + string(verb)
					for _, value := range values {
						fmt.Fprintf(&src, "printf \"%%s\\t[%s]\\n\", %q, %s\n", format, format+" "+value, value)
					}
				}
			}
		}
	}
	src.WriteString("}\n")

	srcPath := filepath.Join(t.TempDir(), "printf.awk")
	err := os.WriteFile(srcPath, []byte(src.String()), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(awkExe, "-f", srcPath)
	cmd.Env = []string{"LC_ALL=C"}
	expected, err := cmd.Output()
	if err != nil {
		t.Fatalf("error running %s: %v", awkExe, err)
	}

	prog, err := parser.ParseProgram([]byte(src.String()), nil)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	_, err = interp.ExecProgram(prog, &interp.Config{Output: &output})
	if err != nil {
		t.Fatal(err)
	}

	expectedLines := strings.Split(string(expected), "\n")
	outputLines := strings.Split(output.String(), "\n")
	if len(outputLines) != len(expectedLines) {
		t.Fatalf("expected %d lines, got %d", len(expectedLines), len(outputLines))
	}
	failures := 0
	for i := range expectedLines {
		if outputLines[i] != expectedLines[i] {
			t.Errorf("expected %q, got %q", expectedLines[i], outputLines[i])
			failures++
			if failures >= 20 {
				t.Fatalf("too many failures")
			}
		}
	}
}

func TestCharsMode(t *testing.T) {
	tests := []struct {
		src string
		in  string
		out string
	}{
		// printf %s
		{`BEGIN { printf "%3s:%.1s", "╋", "╋" }`, "", "  ╋:╋"},

		// printf %c
		{`BEGIN { printf "%c", 128 }`, "", "\u0080"},
		{`BEGIN { printf "%c", 255 }`, "", "ÿ"},
		{`BEGIN { printf "%c", 256 }`, "", "Ā"},
		{`BEGIN { printf "%c", 4660 }`, "", "\u1234"},
		{`BEGIN { printf "%c %c %c", "Ā", "ĀĀĀ", "Āx" }`, "", "Ā Ā Ā"},

		// index()
		{`BEGIN { print index("föö", "f"), index("föö0", 0), index("föö", "ö"), index("föö", "x") }`, "", "1 4 2 0\n"},

		// length()
		{`BEGIN { print length("a"), length("絵") }`, "", "1 1\n"},
		{`BEGIN { $0="a"; print length(); $0 = "絵"; print length() }`, "", "1\n1\n"},

		// match()
		{`BEGIN { print match("絵 fööd y", /[föd]+/), RSTART, RLENGTH }`, "", "3 3 4\n"},

		// substr()
		{`BEGIN { print substr("food", 1), substr("fööd", 1) }`, "", "food fööd\n"},
		{`BEGIN { print substr("food", 1, 2), substr("fööd", 1, 2) }`, "", "fo fö\n"},
		{`BEGIN { print substr("food", 1, 4), substr("fööd", 1, 4) }`, "", "food fööd\n"},
		{`BEGIN { print substr("food", 1, 8), substr("fööd", 1, 8) }`, "", "food fööd\n"},
		{`BEGIN { print substr("food", 2), substr("fööd", 2) }`, "", "ood ööd\n"},
		{`BEGIN { print substr("food", 2, 2), substr("fööd", 2, 2) }`, "", "oo öö\n"},
		{`BEGIN { print substr("food", 2, 3), substr("fööd", 2, 3) }`, "", "ood ööd\n"},
		{`BEGIN { print substr("food", 2, 8), substr("fööd", 2, 8) }`, "", "ood ööd\n"},
		{`BEGIN { print substr("food", 0, 8), substr("fööd", 0, 8) }`, "", "food fööd\n"},
		{`BEGIN { print substr("food", -1, 8), substr("fööd", -1, 8) }`, "", "food fööd\n"},
		{`BEGIN { print substr("food", 5, 8), substr("fööd", 5, 8) }`, "", " \n"},
		{`BEGIN { print substr("food", 2, -3), substr("fööd", 2, -3) }`, "", " \n"},
		{`BEGIN { printf "[%s][%s][%s]", substr("fööd", 1e20), substr("fööd", 1e20, 3), substr("fööd", 2, 1e20) }`, "", "[][][ööd]"},
	}
	for _, test := range tests {
		testName := test.src
		if len(testName) > 70 {
			testName = testName[:70]
		}
		t.Run(testName, func(t *testing.T) {
			testGoAWK(t, test.src, test.in, test.out, "", nil, func(config *interp.Config) {
				config.Chars = true
			})
		})
	}
}

func TestShellCommand(t *testing.T) {
	testGoAWK(t, `BEGIN { system("echo hello world") }`, "", "hello world\n", "", nil, nil)

	if runtime.GOOS == "windows" {
		testGoAWK(t, `BEGIN { system("echo hello world") }`, "", "hello world\n", "", nil,
			func(config *interp.Config) {
				config.ShellCommand = []string{"cmd.exe", "/c"}
			})
	} else {
		testGoAWK(t, `BEGIN { system("world") }`, "", "hello world\n", "", nil,
			func(config *interp.Config) {
				config.ShellCommand = []string{"/bin/echo", "hello"}
			})
		testGoAWK(t, `BEGIN { "world" | getline; print }`, "", "hello world\n", "", nil,
			func(config *interp.Config) {
				config.ShellCommand = []string{"/bin/echo", "hello"}
			})
		testGoAWK(t, `BEGIN { print "hello world" | "-" }`, "", "hello world\n", "", nil,
			func(config *interp.Config) {
				config.ShellCommand = []string{"/bin/cat"}
			})
		testGoAWK(t, `BEGIN { print system("echo hi") }`, "", "exec: \"foobar3982\": executable file not found in $PATH\n-1\n", "", nil,
			func(config *interp.Config) {
				config.ShellCommand = []string{"foobar3982"}
			})
	}
}

// fakeExec is a Config.Exec that runs a few made-up commands without a shell.
func fakeExec(ctx context.Context, cmdline string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	name, arg, _ := strings.Cut(cmdline, " ")
	switch name {
	case "echo":
		_, err := fmt.Fprintln(stdout, arg)
		return 0, err
	case "warn":
		_, err := fmt.Fprintln(stderr, arg)
		return 0, err
	case "upper":
		b, err := io.ReadAll(stdin)
		if err != nil {
			return 0, err
		}
		_, err = io.WriteString(stdout, strings.ToUpper(string(b)))
		return 0, err
	case "yes":
		for i := 0; i < 1000000; i++ {
			if _, err := io.WriteString(stdout, "y\n"); err != nil {
				return 1, nil
			}
		}
		return 0, nil
	case "exit":
		return strconv.Atoi(arg)
	case "ctx":
		return ctx.Value(execKey{}).(int), nil
	case "cat":
		_, err := io.Copy(stdout, stdin)
		return 0, err
	case "drain":
		// Says it has started, then reads stdin in small chunks till EOF.
		if _, err := io.WriteString(stdout, "started\n"); err != nil {
			return 1, nil
		}
		buf := make([]byte, 10)
		for {
			_, err := stdin.Read(buf)
			if err == io.EOF {
				return 0, nil
			}
			if err != nil {
				return 0, err
			}
		}
	case "spam":
		// Like yes | head, but writes each line separately.
		n, err := strconv.Atoi(arg)
		if err != nil {
			return 0, err
		}
		for i := 0; i < n; i++ {
			if _, err := io.WriteString(stdout, "s\n"); err != nil {
				return 1, nil
			}
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%s: not found", name)
}

type execKey struct{}

func TestExec(t *testing.T) {
	tests := []struct {
		src string
		in  string
		out string
	}{
		{`BEGIN { print system("echo foo") }`, "", "foo\n0\n"},
		{`BEGIN { print system("exit 3") }`, "", "3\n"},
		{`BEGIN { print system("warn oops") }`, "", "oops\n0\n"},
		{`BEGIN { system("upper") }`, "abc\n", "ABC\n"},
		{`BEGIN { print system("nope") }`, "", "nope: not found\n-1\n"},
		{`BEGIN { printf "x"; system("echo y") }`, "", "xy\n"},
		{`BEGIN { "echo foo" | getline x; print x; print close("echo foo") }`, "", "foo\n0\n"},
		{`BEGIN { while (("echo a b" | getline) > 0) n++; print n, $2 }`, "", "1 b\n"},
		{`BEGIN { "exit 4" | getline; print close("exit 4") }`, "", "4\n"},
		{`BEGIN { "yes" | getline x; print x; print close("yes") }`, "", "y\n1\n"},
		{`BEGIN { print ("nope" | getline); print close("nope") }`, "", "0\nerror closing \"nope\": nope: not found\n-1\n"},
		{`BEGIN { print "a" | "upper"; print "b" | "upper"; print close("upper") }`, "", "A\nB\n0\n"},
		{`BEGIN { print "a" | "exit 5"; print close("exit 5") }`, "", "5\n"},
		{`BEGIN { print "x" | "upper" }`, "", "X\n"},
		{`BEGIN { print "x" | "nope" }`, "", "error closing \"nope\": nope: not found\n"},
		{`BEGIN { "nope" | getline; print "end" }`, "", "end\nerror closing \"nope\": nope: not found\n"},
	}
	for _, test := range tests {
		t.Run(test.src, func(t *testing.T) {
			testGoAWK(t, test.src, test.in, test.out, "", nil, func(config *interp.Config) {
				config.Exec = fakeExec
			})
		})
	}
}

// TestPipeConcurrentOutput tests that a command started by print | "cmd" or
// "cmd" | getline can write to Output and Error while the program also writes
// to them (run with -race to check), and that each record the program prints
// is written whole, not interleaved with the command's output.
func TestPipeConcurrentOutput(t *testing.T) {
	const srcFormat = `BEGIN {
	print "" | "%[1]s"  # writes lines of "s" to Output while we print
	for (i = 0; i < 1000; i++) {
		print "piped" | "cat"
		print "o", "u", "t"
		print "e", "r", "r" > "/dev/stderr"
	}
	close("cat")
	while (("cat" | getline line) > 0) {
		print "r", "e", "a", "d"
		print "e", "r", "r" > "/dev/stderr"
	}
	close("%[1]s")
}`
	for _, name := range []string{"Exec", "os/exec"} {
		t.Run(name, func(t *testing.T) {
			if name == "os/exec" && runtime.GOOS == "windows" {
				t.Skip("skipping on Windows: no cat command")
			}
			spam := "yes s | head -n 10000"
			if name == "Exec" {
				spam = "spam 10000"
			}
			prog, err := parser.ParseProgram([]byte(fmt.Sprintf(srcFormat, spam)), nil)
			if err != nil {
				t.Fatalf("error parsing: %v", err)
			}
			var out bytes.Buffer
			config := &interp.Config{
				Stdin:  strings.NewReader(strings.Repeat("x\n", 1000)),
				Output: &out,
				Error:  &out,
			}
			if name == "Exec" {
				config.Exec = fakeExec
			}
			_, err = interp.ExecProgram(prog, config)
			if err != nil {
				t.Fatalf("error executing: %v", err)
			}
			counts := make(map[string]int)
			for _, line := range strings.Split(strings.TrimSuffix(normalizeNewlines(out.String()), "\n"), "\n") {
				counts[line]++
			}
			expected := map[string]int{"s": 10000, "piped": 1000, "o u t": 1000, "r e a d": 1000, "e r r": 2000}
			if !reflect.DeepEqual(counts, expected) {
				t.Fatalf("expected line counts %v, got %v", expected, counts)
			}
		})
	}
}

// TestPipeConcurrentInput tests that a command started by "cmd" | getline can
// read Stdin while the program also reads it (run with -race to check).
func TestPipeConcurrentInput(t *testing.T) {
	const src = `
NR == 1 { "%[1]s" | getline line }  # reads Stdin while we do
END { close("%[1]s"); print line }
`
	for _, name := range []string{"Exec", "os/exec"} {
		t.Run(name, func(t *testing.T) {
			if name == "os/exec" && runtime.GOOS == "windows" {
				t.Skip("skipping on Windows: no cat command")
			}
			drain := "echo started; cat >/dev/null"
			if name == "Exec" {
				drain = "drain"
			}
			prog, err := parser.ParseProgram([]byte(fmt.Sprintf(src, drain)), nil)
			if err != nil {
				t.Fatalf("error parsing: %v", err)
			}
			var out bytes.Buffer
			config := &interp.Config{
				Stdin:  strings.NewReader(strings.Repeat("x\n", 100000)),
				Output: &out,
			}
			if name == "Exec" {
				config.Exec = fakeExec
			}
			_, err = interp.ExecProgram(prog, config)
			if err != nil {
				t.Fatalf("error executing: %v", err)
			}
			if normalizeNewlines(out.String()) != "started\n" {
				t.Fatalf("expected output %q, got %q", "started\n", out.String())
			}
		})
	}
}

func TestExecContext(t *testing.T) {
	prog, err := parser.ParseProgram([]byte(`BEGIN { print system("ctx") }`), nil)
	if err != nil {
		t.Fatalf("error parsing: %v", err)
	}
	interpreter, err := interp.New(prog)
	if err != nil {
		t.Fatalf("error creating interpreter: %v", err)
	}
	var out bytes.Buffer
	ctx := context.WithValue(context.Background(), execKey{}, 7)
	_, err = interpreter.ExecuteContext(ctx, &interp.Config{
		Output: &out,
		Exec:   fakeExec,
	})
	if err != nil {
		t.Fatalf("error executing: %v", err)
	}
	if got := normalizeNewlines(out.String()); got != "7\n" {
		t.Fatalf("expected %q, got %q", "7\n", got)
	}
}

func TestExecCancel(t *testing.T) {
	for _, src := range []string{
		`BEGIN { "c" | getline }`,
		`BEGIN { "c" | getline; close("c") }`,
		`BEGIN { print "x" | "c" }`,
		`BEGIN { print "x" | "c"; close("c") }`,
	} {
		t.Run(src, func(t *testing.T) {
			prog, err := parser.ParseProgram([]byte(src), nil)
			if err != nil {
				t.Fatalf("error parsing: %v", err)
			}
			interpreter, err := interp.New(prog)
			if err != nil {
				t.Fatalf("error creating interpreter: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var stderr bytes.Buffer
			_, _ = interpreter.ExecuteContext(ctx, &interp.Config{
				Output: io.Discard,
				Error:  &stderr,
				Exec: func(ctx context.Context, cmdline string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
					cancel()
					return 0, ctx.Err()
				},
			})
			if stderr.Len() != 0 {
				t.Fatalf("expected no error output, got %q", stderr.String())
			}
		})
	}
}

// TestStderrOutput tests programs that write to stderr as well as stdout
// (interpTests compares stdout only, and testGoAWK merges the two streams).
func TestStderrOutput(t *testing.T) {
	tests := []struct {
		name string
		src  string
		out  string
		err  string
	}{
		{"system", `BEGIN { print system(">&2 echo error") }`, "0\n", "error\n"},
		{"pipe", `BEGIN { print "foo" |">&2 echo error" }`, "", "error\n"},
		{"redirect", `BEGIN { print 1 >"/dev/stderr"; print 2 }`, "2\n", "1\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("skipping on Windows: these use Unix shell redirection")
			}
			prog, err := parser.ParseProgram([]byte(test.src), nil)
			if err != nil {
				t.Fatalf("error parsing: %v", err)
			}
			var outBuf, errBuf bytes.Buffer
			_, err = interp.ExecProgram(prog, &interp.Config{
				Output: &outBuf,
				Error:  &errBuf,
			})
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got := normalizeNewlines(outBuf.String()); got != test.out {
				t.Errorf("expected stdout %q, got %q", test.out, got)
			}
			if got := normalizeNewlines(errBuf.String()); got != test.err {
				t.Errorf("expected stderr %q, got %q", test.err, got)
			}
		})
	}
}

func TestDevStdfile(t *testing.T) {
	prog, err := parser.ParseProgram([]byte(`
BEGIN {
    print "Output." >"/dev/stdout"
    print "Error!" >"/dev/stderr"
}`), nil)
	if err != nil {
		t.Fatalf("error parsing: %v", err)
	}
	var outBuf bytes.Buffer
	var errBuf bytes.Buffer
	config := &interp.Config{
		Output: &outBuf,
		Error:  &errBuf,
	}
	_, err = interp.ExecProgram(prog, config)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	gotOutput := normalizeNewlines(outBuf.String())
	expectedOutput := "Output.\n"
	if gotOutput != expectedOutput {
		t.Fatalf("expected stdout %q, got %q", expectedOutput, outBuf.String())
	}

	gotError := normalizeNewlines(errBuf.String())
	expectedError := "Error!\n"
	if gotError != expectedError {
		t.Fatalf("expected stderr %q, got %q", expectedError, gotError)
	}
}

func TestSystemCommandNotFound(t *testing.T) {
	prog, err := parser.ParseProgram([]byte(`BEGIN { print system("foobar3982") }`), nil)
	if err != nil {
		t.Fatalf("error parsing: %v", err)
	}
	outBuf := &bytes.Buffer{}
	config := &interp.Config{
		Output: outBuf,
		Error:  outBuf,
	}
	_, err = interp.ExecProgram(prog, config)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	got := outBuf.String()
	if !strings.Contains(got, "foobar3982") || !(strings.Contains(got, "not found") || strings.Contains(got, "denied")) {
		t.Fatalf(`expected output to contain "foobar3982" and "not found" or "denied", got %q`, got)
	}
}

type mockFlusher struct {
	bytes.Buffer
	flushes []string
}

func (f *mockFlusher) Flush() error {
	f.flushes = append(f.flushes, normalizeNewlines(f.String()))
	return nil
}

func TestFlushes(t *testing.T) {
	src := `
BEGIN {
	print fflush()
	print "x"
	print "y"
	print fflush()
	print "z"
	print fflush("")
}`
	f := &mockFlusher{}
	testGoAWK(t, src, "", "", "", nil, func(config *interp.Config) {
		config.Output = f
	})
	// The last one is from GoAWK itself flushing output after finishing
	expected := []string{"", "0\nx\ny\n", "0\nx\ny\n0\nz\n", "0\nx\ny\n0\nz\n0\n"}
	if !reflect.DeepEqual(f.flushes, expected) {
		t.Fatalf("expected flushes %q, got %q", expected, f.flushes)
	}

	// Ensure output is flushed before getline reads from stdin
	src = `
BEGIN {
	printf "Prompt: "
	getline x
	print x
}`
	f = &mockFlusher{}
	testGoAWK(t, src, "42\n", "", "", nil, func(config *interp.Config) {
		config.Output = f
	})
	expected = []string{"Prompt: ", "Prompt: 42\n"}
	if !reflect.DeepEqual(f.flushes, expected) {
		t.Fatalf("expected flushes %q, got %q", expected, f.flushes)
	}

	// Ensure output is flushed before system()
	src = `
BEGIN {
  print "one"
  system("echo .")
  print "two"
}`
	f = &mockFlusher{}
	testGoAWK(t, src, "", "", "", nil, func(config *interp.Config) {
		config.Output = f
	})
	expected = []string{"one\n", "one\n.\ntwo\n"}
	if !reflect.DeepEqual(f.flushes, expected) {
		t.Fatalf("expected flushes %q, got %q", expected, f.flushes)
	}
}

type errorFlusher struct {
	bytes.Buffer
}

func (f *errorFlusher) Flush() error {
	return errors.New("that's not good, hackers")
}

func TestFlushError(t *testing.T) {
	f := &errorFlusher{}
	testGoAWK(t, `BEGIN { fflush() }`, "", "", "", nil, func(config *interp.Config) {
		config.Output = f
		config.Error = f
	})
	expected := "error flushing \"stdout\": that's not good, hackers\n"
	if f.String() != expected {
		t.Fatalf("expected/got:\n%q\n%q", expected, f.String())
	}
}

func TestEnviron(t *testing.T) {
	os.Setenv("GOAWK_TEN", "10") // to test that ENVIRON[x] is numeric string
	src := `
BEGIN {
	n = 0
	for (k in ENVIRON)
		n++
	print(n, ENVIRON["USER"], ENVIRON["GOAWK_TEN"] < 2)
}`
	expected := fmt.Sprintf("%d %s 0\n", len(os.Environ()), os.Getenv("USER"))
	testGoAWK(t, src, "", expected, "", nil, nil)

	expected = "2 bob 0\n"
	testGoAWK(t, src, "", expected, "", nil, func(config *interp.Config) {
		config.Environ = []string{"USER", "bob", "GOAWK_TEN", "10"}
	})

	expected = "0  1\n"
	testGoAWK(t, src, "", expected, "", nil, func(config *interp.Config) {
		config.Environ = []string{}
	})

	testGoAWK(t, src, "", "", "length of config.Environ must be a multiple of 2, not 3", nil, func(config *interp.Config) {
		config.Environ = []string{"b", "a", "d"}
	})
}

func TestExit(t *testing.T) {
	tests := []struct {
		src    string
		out    string
		status int
	}{
		{`BEGIN { print "x"; exit; print "y" }  { print "a" }  END { print "z" }`, "x\nz\n", 0},
		{`BEGIN { print "x"; exit 1+2; print "y" }  { print "a" }  END { print "z" }`, "x\nz\n", 3},
		{`{ print "x"; exit; print "y" }  END { print "z" }`, "x\nz\n", 0},
		{`{ print "x"; exit 1+2; print "y" }  END { print "z" }`, "x\nz\n", 3},
		{`END { print "x"; exit; print "y" }`, "x\n", 0},
		{`END { print "x"; exit 1+2; print "y" }`, "x\n", 3},
		{`BEGIN { print "x"; exit 42 }  END { print "z"; exit }`, "x\nz\n", 42},
		{`BEGIN { print "x"; exit }  END { print "z"; exit 43 }`, "x\nz\n", 43},
		{`BEGIN { print "x"; exit 44 }  { print "a"; exit }`, "x\n", 44},
	}
	for _, test := range tests {
		t.Run(test.src, func(t *testing.T) {
			prog, err := parser.ParseProgram([]byte(test.src), nil)
			if err != nil {
				t.Fatalf("error parsing: %v", err)
			}
			outBuf := &bytes.Buffer{}
			config := &interp.Config{
				Stdin:  strings.NewReader("line\n"),
				Output: outBuf,
			}
			status, err := interp.ExecProgram(prog, config)
			if err != nil {
				t.Fatalf("error interpreting: %v", err)
			}
			normalized := normalizeNewlines(outBuf.String())
			if normalized != test.out {
				t.Fatalf("expected/got:\n%q\n%q", test.out, normalized)
			}
			if status != test.status {
				t.Fatalf("expected status %d, got %d", test.status, status)
			}
		})
	}
}

// A bare 'END {}' should consume the input (issue #228).
func TestENDConsumesInput(t *testing.T) {
	prog, err := parser.ParseProgram([]byte("END {}"), nil)
	if err != nil {
		t.Fatalf("error parsing: %v", err)
	}
	input := strings.NewReader("1\n2\n3\n")
	outBuf := &bytes.Buffer{}
	config := &interp.Config{
		Stdin:  input,
		Output: outBuf,
	}
	_, err = interp.ExecProgram(prog, config)
	if err != nil {
		t.Fatalf("error interpreting: %v", err)
	}
	if outBuf.String() != "" {
		t.Fatalf("output expected/got:\n%q\n%q", "", outBuf.String())
	}
	// Ensure there's no input remaining to be read.
	b, err := io.ReadAll(input)
	if err != nil {
		t.Fatalf("error reading input: %v", err)
	}
	if string(b) != "" {
		t.Fatalf("input expected/got:\n%q\n%q", "", string(b))
	}
}

type newlineTest struct {
	src       string
	in        string
	out       string
	err       string
	configure func(config *interp.Config)
}

var nl = func() string {
	if runtime.GOOS == "windows" {
		return "\r\n"
	}
	return "\n"
}()

var newlineTests = []newlineTest{{
	`BEGIN { printf 'smart\nnewline\n' }`, "", "smart" + nl + "newline" + nl, "",
	func(config *interp.Config) { config.NewlineOutput = interp.SmartNewlineMode },
}, {
	`BEGIN { printf 'raw\nnewline\n' }`, "", "raw\nnewline\n", "",
	func(config *interp.Config) { config.NewlineOutput = interp.RawNewlineMode },
}, {
	`BEGIN { printf 'crlf\nnewline\n' }`, "", "crlf\r\nnewline\r\n", "",
	func(config *interp.Config) { config.NewlineOutput = interp.CRLFNewlineMode },
}, {
	`BEGIN { print 1, " smart " }`, "", "1,\" smart \"" + nl, "",
	func(config *interp.Config) {
		config.OutputMode = interp.CSVMode
		config.NewlineOutput = interp.SmartNewlineMode
	},
}, {
	`BEGIN { print 2, " raw " }`, "", "2,\" raw \"\n", "",
	func(config *interp.Config) {
		config.OutputMode = interp.CSVMode
		config.NewlineOutput = interp.RawNewlineMode
	},
}, {
	`BEGIN { print 3, " crlf " }`, "", "3,\" crlf \"\r\n", "",
	func(config *interp.Config) {
		config.OutputMode = interp.CSVMode
		config.NewlineOutput = interp.CRLFNewlineMode
	},
}}

func TestNewline(t *testing.T) {
	for _, test := range newlineTests {
		testName := test.src
		if len(testName) > 70 {
			testName = testName[:70]
		}
		t.Run(testName, func(t *testing.T) {
			testGoAWKRaw(t, test.src, test.in, test.out, test.err, nil, test.configure)
		})
	}
}

type csvTest struct {
	src       string
	in        string
	out       string
	err       string
	configure func(config *interp.Config)
}

var csvTests = []csvTest{
	// INPUTMODE combinations
	{`BEGIN { INPUTMODE="" } { print $1, $3 }`, "name,email\nBob C. Smith,bob@smith.com\nJane X. Brown,jane@brown.com", "name,email \nBob Smith,bob@smith.com\nJane Brown,jane@brown.com\n", "", nil},
	{`BEGIN { INPUTMODE="csv header" } { print $1, $3 }`, "name,email,age\nBob\tSmith,bob@smith.com,42\n\nJane,jane@brown.com,37\n# not a comment", "Bob\tSmith 42\nJane 37\n# not a comment \n", "", nil},
	{`BEGIN { INPUTMODE="csv separator=|" } { print $1, $3 }`, "Bob,Smith|bob@smith.com|42\nJane|jane@brown.com|37", "Bob,Smith 42\nJane 37\n", "", nil},
	{`BEGIN { INPUTMODE="csv comment=#" } { print $1, $3 }`, "# this is a comment\nBob\tSmith,bob@smith.com,42\nJane,jane@brown.com,37", "Bob\tSmith 42\nJane 37\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { print $1, $3 }`, "name,email,age\nBob,bob@smith.com,42\nJane,jane@brown.com,37", "name age\nBob 42\nJane 37\n", "", nil},
	{`BEGIN { INPUTMODE="csv header" } { print @"age", @"name" }`, "name,email,age\nBob,bob@smith.com,42\nJane,jane@brown.com,37", "42 Bob\n37 Jane\n", "", nil},
	{`BEGIN { INPUTMODE="csv header" } { x="name"; print @"age", @x }`, "name,age\nBob,42", "42 Bob\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { print @"age", @"name" }`, "name,email,age\nBob,bob@smith.com,42\nJane,jane@brown.com,37", "", `no field names for @; use -H or add "header" to INPUTMODE, and use "getline" first if in BEGIN`, nil},
	{`BEGIN { INPUTMODE="csv header"; print @"age", @"name" }`, "name,email,age\nBob,bob@smith.com,42\nJane,jane@brown.com,37", "", `no field names for @; use -H or add "header" to INPUTMODE, and use "getline" first if in BEGIN`, nil},
	{`BEGIN { INPUTMODE="csv header"; getline; print @"age", @"name" }`, "name,email,age\nBob,bob@smith.com,42\nJane,jane@brown.com,37", "42 Bob\n", "", nil},
	{`BEGIN { INPUTMODE="tsv header" } { print $1, $3 }`, "name\temail\tage\nBob,Smith\tbob@smith.com\t42\nJane\tjane@brown.com\t37", "Bob,Smith 42\nJane 37\n", "", nil},

	// OUTPUTMODE combinations
	{`BEGIN { OUTPUTMODE="csv" } { print $2, $1 }`, "a\"b c\nd e", "c,\"a\"\"b\"\ne,d\n", "", nil},
	{`BEGIN { OUTPUTMODE="tsv" } { print $2, $1 }`, "a\"b c\nd e", "c\t\"a\"\"b\"\ne\td\n", "", nil},
	{`BEGIN { OUTPUTMODE="csv separator=|" } { print $2, $1 }`, "a\"b c\nd e", "c|\"a\"\"b\"\ne|d\n", "", nil},

	// Both input and output in CSV (or TSV) mode
	{`BEGIN { INPUTMODE="csv header"; OUTPUTMODE="csv"; print "age", "name" } { print $2, $1 }`, "name,age\nBob,42\n\"J B\",37\n\"A\"\"B\",7", "age,name\n42,Bob\n37,J B\n7,\"A\"\"B\"\n", "", nil},
	{`BEGIN { INPUTMODE="csv"; OUTPUTMODE="tsv"; } { $1=$1; print }`, "name,age\nBob,42\n\"J B\",37\n\"A\"\"B\",7", "name\tage\nBob\t42\nJ B\t37\n\"A\"\"B\"\t7\n", "", nil},

	// Configure via interp.Config struct
	{`{ print $2, $1 }`, "name,age\nBob,42", "age name\n42 Bob\n", "", func(config *interp.Config) {
		config.InputMode = interp.CSVMode
	}},
	{`{ print $2, $1 }`, "name\tage\nBob\t42", "age name\n42 Bob\n", "", func(config *interp.Config) {
		config.InputMode = interp.TSVMode
	}},
	{`{ print $2, $1 }`, "# comment\nBob;42", "42 Bob\n", "", func(config *interp.Config) {
		config.InputMode = interp.CSVMode
		config.CSVInput.Separator = ';'
		config.CSVInput.Comment = '#'
	}},
	{`{ print $1, $2 }`, "", "", "input mode configuration not valid in default input mode", func(config *interp.Config) {
		config.CSVInput.Separator = ';'
	}},
	{`{ print $2, $1 }`, "Bob,42\nJane,37", "42\tBob\n37\tJane\n", "", func(config *interp.Config) {
		config.InputMode = interp.CSVMode
		config.OutputMode = interp.TSVMode
	}},
	{`BEGIN { INPUTMODE="tsv header"; OUTPUTMODE="csv" } { print @"age", @"name" }`, "name\tage\nBob\t42", "42,Bob\n", "", func(config *interp.Config) {
		config.InputMode = interp.CSVMode // will be overridden by BEGIN
		config.OutputMode = interp.TSVMode
	}},
	{`{ print @"age", @"name" }`, "name\tage\nBob\t42", "42,Bob\n", "", func(config *interp.Config) {
		config.InputMode = interp.CSVMode // will be overridden by Vars
		config.OutputMode = interp.TSVMode
		config.Vars = []string{"INPUTMODE", "tsv header", "OUTPUTMODE", "csv"}
	}},
	{`{ print $2, $1 }`, "Bob 42", "42,Bob\n", "", func(config *interp.Config) {
		config.OutputMode = interp.CSVMode
	}},
	{`{ print $2, $1 }`, "Bob 42", "42\tBob\n", "", func(config *interp.Config) {
		config.OutputMode = interp.TSVMode
	}},
	{`{ print $2, $1 }`, "Bob 42", "42;Bob\n", "", func(config *interp.Config) {
		config.OutputMode = interp.CSVMode
		config.CSVOutput.Separator = ';'
	}},
	{`{ print $1, $2 }`, "", "", "output mode configuration not valid in default output mode", func(config *interp.Config) {
		config.CSVOutput.Separator = ';'
	}},

	// $0 still works as expected in CSV mode
	{`BEGIN { INPUTMODE="csv header" } { print }`, "name,age\nBob,42\nJane,37", "Bob,42\nJane,37\n", "", nil},
	{`BEGIN { INPUTMODE="csv header" } { print $0 }`, "name,age\nBob,42\nJane,37", "Bob,42\nJane,37\n", "", nil},
	{`BEGIN { INPUTMODE="csv header" } { print $0; $0=NR; print $0 }`, "name,age\nBob,42\nJane,37", "Bob,42\n1\nJane,37\n2\n", "", nil},
	{`BEGIN { INPUTMODE="csv header comment=#" } { print $0 } END { for (i=1; i in FIELDS; i++) print i, FIELDS[i] }`,
		"# comment\n\nname,age\n# comment\n\nBob,42\n# comment\nJane,37\n\nFoo,5",
		"Bob,42\nJane,37\nFoo,5\n1 name\n2 age\n", "", nil},

	// CSV filters
	{`BEGIN { INPUTMODE="csv header" } /foo/ { print $2 }`, "id,type\n1,food\n2,bar\n3,foo\n", "food\nfoo\n", "", nil},
	{`BEGIN { INPUTMODE="csv header" } $1==2 { print $2 }`, "id,type\n1,food\n2,bar\n3,foo\n", "bar\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { s += $-1 } END { print s }`, "a,1\nb,2\nc,3\n", "6\n", "", nil},

	// Updating fields
	{`BEGIN { INPUTMODE="csv" } { $1 = $1 $1; print $1, $2 }`, "a,1\nb,2", "aa 1\nbb 2\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { $1 = $1 $1; print }`, "a,1\nb,2", "aa 1\nbb 2\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { $0 = "X,3"; print $1, $2 }`, "a,1\nb,2", "X 3\nX 3\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { $0 = "X,3"; print }`, "a,1\nb,2", "X,3\nX,3\n", "", nil},
	{`BEGIN { INPUTMODE=OUTPUTMODE="csv" } { $1 = $1 $1; print $1, $2 }`, "a,1\nb,2", "aa,1\nbb,2\n", "", nil},
	{`BEGIN { INPUTMODE=OUTPUTMODE="csv" } { $1 = $1 $1; print }`, "a,1\nb,2", "aa,1\nbb,2\n", "", nil},
	{`BEGIN { INPUTMODE=OUTPUTMODE="csv" } { $0 = "X,3"; print $1, $2 }`, "a,1\nb,2", "X,3\nX,3\n", "", nil},
	{`BEGIN { INPUTMODE=OUTPUTMODE="csv" } { $0 = "X,3"; print }`, "a,1\nb,2", "X,3\nX,3\n", "", nil},
	{`BEGIN { OUTPUTMODE="csv"; $0 = "a b c"; printf "%s|%s %s %s\n", $0, $1, $2, $3; NF=2; printf "%s|%s %s\n", $0, $1, $2 }`, "", "a b c|a b c\na,b|a b\n", "", nil},
	{`BEGIN { OUTPUTMODE="csv"; $0 = "a b c"; printf "%s|%s %s %s\n", $0, $1, $2, $3; NF=4; printf "%s|%s %s %s %s\n", $0, $1, $2, $3, $4 }`, "", "a b c|a b c\na,b,c,|a b c \n", "", nil},

	// FIELDS array
	{`BEGIN { INPUTMODE="csv header" } NR==1 { for (i=1; i in FIELDS; i++) print i, FIELDS[i] }`, "name,email,age\na,b,c", "1 name\n2 email\n3 age\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } NR==1 { for (i=1; i in FIELDS; i++) print FIELDS[i] }`, "name,email,age\na,b,c", "", "", nil},

	// Parsing and formatting of INPUTMODE and OUTPUTMODE special variables
	{`BEGIN { INPUTMODE="csv separator=,"; print INPUTMODE }`, "", "csv\n", "", nil},
	{`BEGIN { INPUTMODE="csv header=true comment=# separator=|"; print INPUTMODE }`, "", "csv separator=| comment=# header\n", "", nil},
	{`BEGIN { OUTPUTMODE="csv separator=,"; printf "%s", OUTPUTMODE }`, "", "csv", "", nil},
	{`BEGIN { OUTPUTMODE="csv separator=|"; printf "%s", OUTPUTMODE }`, "", "csv separator=|", "", nil},

	// Ignores UTF-8 byte order mark (BOM) at start of CSV file
	{`BEGIN { INPUTMODE="csv" } { print $1=="foo" }`, "\ufefffoo,bar\n\ufefffoo,bar", "1\n0\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { print $0 }`, "\ufeffa,b", "a,b\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { print $0 }`, "\ufeffa,b\nc,d\n", "a,b\nc,d\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } { print $0 }`, "\ufeffa,b\n\ufeffc,d\n", "a,b\n\ufeffc,d\n", "", nil},
	{`BEGIN { INPUTMODE="csv" } END { print NR }`, "\ufeff", "0\n", "", nil},
	{`BEGIN { INPUTMODE="csv header" } { print @"b" }`, "\ufeffa,b\n1,2\n3,4\n", "2\n4\n", "", nil},

	// Two-argument split() parses in CSV mode if input mode is CSV
	{`
BEGIN {
    INPUTMODE = "csv"
    split("foo,\"bar baz\",,x", a)
    for (i=1; i in a; i++) print i ": " a[i]
    split("a,b c,d", a)
    for (i=1; i in a; i++) print i ": " a[i]
}`, "", "1: foo\n2: bar baz\n3: \n4: x\n1: a\n2: b c\n3: d\n", "", nil},
	{`
BEGIN {
    INPUTMODE = "tsv"
    split("foo\tbar baz\t\tx", a)
    for (i=1; i in a; i++) print i ": " a[i]
    split("a\tb c\td", a)
    for (i=1; i in a; i++) print i ": " a[i]
}`, "", "1: foo\n2: bar baz\n3: \n4: x\n1: a\n2: b c\n3: d\n", "", nil},
	// Three-argument split() does not parse in CSV mode
	{`
BEGIN {
    INPUTMODE = "csv"
    split("foo,\"bar baz\",,x", a, " ")
    for (i=1; i in a; i++) print i ": " a[i]
}`, "", "1: foo,\"bar\n2: baz\",,x\n", "", nil},

	// Error handling when parsing INPUTMODE and OUTPUTMODE
	{`BEGIN { INPUTMODE="xyz" }`, "", "", `invalid input mode "xyz"`, nil},
	{`BEGIN { INPUTMODE="csv separator=foo" }`, "", "", `invalid CSV/TSV separator "foo"`, nil},
	{`BEGIN { INPUTMODE="csv comment=bar" }`, "", "", `invalid CSV/TSV comment character "bar"`, nil},
	{`BEGIN { INPUTMODE="csv header=x" }`, "", "", `invalid header value "x"`, nil},
	{`BEGIN { INPUTMODE="csv foo=bar" }`, "", "", `invalid input mode key "foo"`, nil},
	{`BEGIN { OUTPUTMODE="xyz" }`, "", "", `invalid output mode "xyz"`, nil},
	{`BEGIN { OUTPUTMODE="csv separator=foo" }`, "", "", `invalid CSV/TSV separator "foo"`, nil},
	{`BEGIN { OUTPUTMODE="csv foo=bar" }`, "", "", `invalid output mode key "foo"`, nil},

	// Other errors
	{`BEGIN { @"x" = "y" }`, "", "", "parse error at 1:14: assigning @ expression not supported", nil},
	{`BEGIN { x="a"; @x = "y" }`, "", "", "parse error at 1:19: assigning @ expression not supported", nil},
	{`BEGIN { @"x" += "y" }`, "", "", "parse error at 1:14: assigning @ expression not supported", nil},
	{`BEGIN { x="a"; @x += "y" }`, "", "", "parse error at 1:19: assigning @ expression not supported", nil},
}

func TestCSV(t *testing.T) {
	for _, test := range csvTests {
		testName := test.src
		if len(testName) > 70 {
			testName = testName[:70]
		}
		t.Run(testName, func(t *testing.T) {
			testGoAWK(t, test.src, test.in, test.out, test.err, nil, test.configure)
		})
	}
}

func TestMultiRead(t *testing.T) {
	tests := []struct {
		name  string
		src   string
		reads []string
		out   string
	}{{
		name:  "CSVUnquotedHeader",
		src:   `BEGIN { INPUTMODE="csv header"; OFS="|" } { print $0, $1, $2 }`,
		reads: []string{"name,age\n", "Bob", ",42\n", "", "Jill,", "37", ""},
		out:   "Bob,42|Bob|42\nJill,37|Jill|37\n",
	}, {
		name:  "CSVQuotedHeader",
		src:   `BEGIN { INPUTMODE="csv header"; OFS="|" } { print $0, $1, $2 }`,
		reads: []string{"name,age\n", "\"Bo", "b\"", ",42\n", "\"Ji\n", "ll\",", "37"},
		out:   "\"Bob\",42|Bob|42\n\"Ji\nll\",37|Ji\nll|37\n",
	}, {
		name:  "CSVUnquotedNewline",
		src:   `BEGIN { INPUTMODE="csv header"; OFS="|" } { print $0, $1, $2 }`,
		reads: []string{"name,age\n", "Bob", ",42\n", "Jill,", "37", "\n"},
		out:   "Bob,42|Bob|42\nJill,37|Jill|37\n",
	}, {
		name:  "CSVQuotedNewline",
		src:   `BEGIN { INPUTMODE="csv header"; OFS="|" } { print $0, $1, $2 }`,
		reads: []string{"name,age\n", "\"Bo", "b\"", ",42\n", "\"Ji\n", "ll\",", "37\n"},
		out:   "\"Bob\",42|Bob|42\n\"Ji\nll\",37|Ji\nll|37\n",
	}, {
		name:  "CSVUnquotedNoHeader",
		src:   `BEGIN { INPUTMODE="csv"; OFS="|" } { print $0, $1, $2 }`,
		reads: []string{"Bob", ",42\n", "", "Jill,", "37", ""},
		out:   "Bob,42|Bob|42\nJill,37|Jill|37\n",
	}, {
		name:  "CSVQuotedNoHeader",
		src:   `BEGIN { INPUTMODE="csv"; OFS="|" } { print $0, $1, $2 }`,
		reads: []string{"\"Bo", "b\"", ",42\n", "\"Ji\n", "ll\",", "37\n"},
		out:   "\"Bob\",42|Bob|42\n\"Ji\nll\",37|Ji\nll|37\n",
	}, {
		name:  "CSVQuotedCRLF",
		src:   `BEGIN { INPUTMODE="csv" } { printf "%s|%s|%s", $0, $1, $2 }`,
		reads: []string{"\"Ji\r\n", "ll\",", "37"},
		out:   "\"Ji\nll\",37|Ji\nll|37",
	}, {
		name:  "CSVBOMSplitBytes",
		src:   `BEGIN { INPUTMODE="csv"; OFS="|" } { print $0, $1, $2 }`,
		reads: []string{"\xef", "\xbb", "\xbfBob", ",42\n", "Jill,37\n"},
		out:   "Bob,42|Bob|42\nJill,37|Jill|37\n",
	}, {
		name:  "RegexRSSeparatorSplitAcrossReads",
		src:   `BEGIN { RS="\n+" } { print NR ": " $0 }`,
		reads: []string{"a\n", "\n", "b\n\n", "\nc\n"},
		out:   "1: a\n2: b\n3: c\n",
	}, {
		name:  "RegexRSRT",
		src:   `BEGIN { RS="x+" } { printf "%s|%s|", $0, RT }`,
		reads: []string{"ax", "xxb", "x"},
		out:   "a|xxx|b|x|",
	}, {
		name:  "RegexRSLookaheadWindow",
		src:   `BEGIN { RS="b|a.{20}z" } { printf "%s|%s|", $0, RT }`,
		reads: []string{"xabcccccccc", "ccccccccccczY"},
		out:   "x|abcccccccccccccccccccz|Y||",
	}, {
		name:  "RegexRSBeyondLookahead", // match ends len(RS) bytes from end: splits early, like gawk
		src:   `BEGIN { RS="b|a.{20}z" } { printf "%s|%s|", $0, RT }`,
		reads: []string{"xabccccccccc", "cccccccccczY"},
		out:   "xa|b|ccccccccccccccccccczY||",
	}, {
		name:  "RegexRSLiteralSeparator",
		src:   `BEGIN { RS="--" } { printf "%s|%s|", $0, RT }`,
		reads: []string{"a--", "b-", "-c"},
		out:   "a|--|b|--|c||",
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			prog, err := parser.ParseProgram([]byte(test.src), nil)
			if err != nil {
				t.Fatalf("error parsing program: %v", err)
			}
			outBuf := &bytes.Buffer{}
			config := &interp.Config{
				Stdin:  &sliceReader{reads: test.reads},
				Output: outBuf,
				Error:  outBuf,
			}
			status, err := interp.ExecProgram(prog, config)
			if err != nil {
				t.Fatalf("error executing program: %v", err)
			}
			out := outBuf.String()
			if runtime.GOOS == "windows" {
				out = normalizeNewlines(out)
			}
			if out != test.out {
				t.Fatalf("expected/got:\n%q\n%q", test.out, out)
			}
			if status != 0 {
				t.Fatalf("expected status 0, got %d", status)
			}
		})
	}
}

func TestFileSystemReadOnly(t *testing.T) {
	fsys := fstest.MapFS{
		"file.txt": &fstest.MapFile{Data: []byte("read test\n")},
	}

	runProgram := func(source string) (output *bytes.Buffer, err error) {
		prog, err := parser.ParseProgram([]byte(source), nil)
		if err != nil {
			t.Fatalf("error parsing: %v", err)
		}
		output = new(bytes.Buffer)
		config := interp.Config{
			Stdin:      strings.NewReader(""),
			Output:     output,
			Error:      io.Discard,
			FileSystem: fsys,
		}
		status, err := interp.ExecProgram(prog, &config)
		if status != 0 {
			t.Fatalf("expected status 0, got %d", status)
		}
		return output, err
	}

	t.Run("cannot write", func(t *testing.T) {
		output, err := runProgram(`BEGIN { print "foo" >"output.txt" }`)
		const expectedErr = "filesystem is read-only"
		if err == nil {
			t.Fatalf("expected error contains %q, got <nil>", expectedErr)
		} else if !strings.Contains(err.Error(), expectedErr) {
			t.Fatalf("expected error contains %q, got %q", expectedErr, err.Error())
		}
		if output.Len() != 0 {
			t.Fatalf("expected empty stdout, got %q", output.String())
		}
	})

	t.Run("cannot append", func(t *testing.T) {
		output, err := runProgram(`BEGIN { print "foo" >>"output.txt" }`)
		const expectedErr = "filesystem is read-only"
		if err == nil {
			t.Fatalf("expected error contains %q, got <nil>", expectedErr)
		} else if !strings.Contains(err.Error(), expectedErr) {
			t.Fatalf("expected error contains %q, got %q", expectedErr, err.Error())
		}
		if output.Len() != 0 {
			t.Fatalf("expected empty stdout, got %q", output.String())
		}
	})

	t.Run("can read", func(t *testing.T) {
		output, err := runProgram(`BEGIN { getline <"file.txt"; print $0 }`)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		const expected = "read test\n"
		normalized := normalizeNewlines(output.String())
		if normalized != expected {
			t.Fatalf("expected output %q, got %q", expected, normalized)
		}
	})

	t.Run("file not found", func(t *testing.T) {
		output, err := runProgram(`BEGIN { print(getline <"does_not_exist") }`)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		const expected = "-1\n"
		normalized := normalizeNewlines(output.String())
		if normalized != expected {
			t.Fatalf("expected output %q, got %q", expected, normalized)
		}
	})
}

// memFS is a simple in-memory filesystem that implements [interp.WriteFS].
type memFS struct {
	fstest.MapFS
}

func (m memFS) Create(name string) (io.WriteCloser, error) {
	file := &fstest.MapFile{}
	m.MapFS[name] = file
	return memFile{file}, nil
}

func (m memFS) Append(name string) (io.WriteCloser, error) {
	file, ok := m.MapFS[name]
	if !ok {
		file = &fstest.MapFile{}
		m.MapFS[name] = file
	}
	return memFile{file}, nil
}

type memFile struct {
	file *fstest.MapFile
}

func (f memFile) Write(buf []byte) (int, error) {
	f.file.Data = append(f.file.Data, buf...)
	return len(buf), nil
}

func (f memFile) Close() error {
	return nil
}

func TestFileSystemWrite(t *testing.T) {
	fsys := memFS{fstest.MapFS{}}
	source := `BEGIN {
		print "one" >"out.txt"     # Create makes a new file
		close("out.txt")
		print "two" >>"out.txt"    # Append adds to the existing file
		close("out.txt")
		print "x" >"trunc.txt"
		close("trunc.txt")
		print "y" >"trunc.txt"     # Create truncates the existing file
	}`
	prog, err := parser.ParseProgram([]byte(source), nil)
	if err != nil {
		t.Fatalf("error parsing: %v", err)
	}
	config := interp.Config{
		Stdin:      strings.NewReader(""),
		Output:     io.Discard,
		Error:      io.Discard,
		FileSystem: fsys,
	}
	status, err := interp.ExecProgram(prog, &config)
	if err != nil {
		t.Fatalf("error executing: %v", err)
	}
	if status != 0 {
		t.Fatalf("expected status 0, got %d", status)
	}

	tests := []struct {
		name     string
		expected string
	}{
		{"out.txt", "one\ntwo\n"},
		{"trunc.txt", "y\n"},
	}
	for _, test := range tests {
		data, err := fs.ReadFile(fsys, test.name)
		if err != nil {
			t.Fatalf("error reading %s: %v", test.name, err)
		}
		normalized := normalizeNewlines(string(data))
		if normalized != test.expected {
			t.Fatalf("expected %s content %q, got %q", test.name, test.expected, normalized)
		}
	}
}

func TestFileSystemArgs(t *testing.T) {
	fsys := fstest.MapFS{
		"one.txt": &fstest.MapFile{Data: []byte("first\nsecond\n")},
		"two.txt": &fstest.MapFile{Data: []byte("third\n")},
	}
	prog, err := parser.ParseProgram([]byte(`{ print FILENAME, FNR, $0 }`), nil)
	if err != nil {
		t.Fatalf("error parsing: %v", err)
	}
	output := new(bytes.Buffer)
	config := interp.Config{
		Stdin:      strings.NewReader(""),
		Output:     output,
		Error:      io.Discard,
		Args:       []string{"one.txt", "two.txt"},
		FileSystem: fsys,
	}
	status, err := interp.ExecProgram(prog, &config)
	if err != nil {
		t.Fatalf("error executing: %v", err)
	}
	if status != 0 {
		t.Fatalf("expected status 0, got %d", status)
	}
	expected := "one.txt 1 first\none.txt 2 second\ntwo.txt 1 third\n"
	normalized := normalizeNewlines(output.String())
	if normalized != expected {
		t.Fatalf("expected output %q, got %q", expected, normalized)
	}
}

// Write a file for tests, failing the test if there's an error.
func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	err := os.WriteFile(path, []byte(contents), 0o644)
	if err != nil {
		t.Fatalf("error writing %s: %v", path, err)
	}
}

// Test that os.DirFS, the most obvious fs.FS implementation, works with
// ordinary AWK filenames: those are cleaned to valid fs.FS paths where
// possible, and getline returns -1 (rather than being a fatal error) for the
// ones that can't be opened.
func TestFileSystemDirFS(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "data.txt"), "hello\n")
	err := os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	if err != nil {
		t.Fatalf("error creating sub directory: %v", err)
	}

	runProgram := func(t *testing.T, source string, args ...string) (string, error) {
		prog, err := parser.ParseProgram([]byte(source), nil)
		if err != nil {
			t.Fatalf("error parsing: %v", err)
		}
		output := new(bytes.Buffer)
		config := interp.Config{
			Stdin:      strings.NewReader(""),
			Output:     output,
			Error:      io.Discard,
			Args:       args,
			FileSystem: os.DirFS(dir),
		}
		_, err = interp.ExecProgram(prog, &config)
		return normalizeNewlines(output.String()), err
	}

	getlineTests := []struct {
		name     string
		expected string
	}{
		{"data.txt", "1 hello"},        // already a valid fs.FS path
		{"./data.txt", "1 hello"},      // cleaned to "data.txt"
		{"sub/../data.txt", "1 hello"}, // cleaned to "data.txt"
		{"nonexistent.txt", "-1 "},     // valid path, but not there
		{"../data.txt", "-1 "},         // outside the filesystem root
		{"/data.txt", "-1 "},           // absolute paths aren't supported
		{"", "-1 "},                    // cleaned to ".", which won't read as a file
	}
	for _, test := range getlineTests {
		t.Run("getline "+test.name, func(t *testing.T) {
			source := `BEGIN { print (getline line <FILE), line }`
			output, err := runProgram(t, strings.Replace(source, "FILE", `"`+test.name+`"`, 1))
			if err != nil {
				t.Fatalf("error executing: %v", err)
			}
			expected := test.expected + "\n"
			if output != expected {
				t.Fatalf("expected output %q, got %q", expected, output)
			}
		})
	}

	t.Run("args", func(t *testing.T) {
		output, err := runProgram(t, `{ print FILENAME, $0 }`, "./data.txt")
		if err != nil {
			t.Fatalf("error executing: %v", err)
		}
		expected := "./data.txt hello\n"
		if output != expected {
			t.Fatalf("expected output %q, got %q", expected, output)
		}
	})

	t.Run("args error", func(t *testing.T) {
		// Unlike getline, a file named in ARGV that can't be opened is fatal.
		_, err := runProgram(t, `{ print }`, "../data.txt")
		if err == nil {
			t.Fatal("expected error, got <nil>")
		}
	})
}

// Test that getline returns -1 rather than being a fatal error when a file
// exists but can't be opened, as other AWK implementations do.
func TestGetlineUnopenableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file permissions work differently on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root, which can read files with no permissions")
	}
	path := filepath.Join(t.TempDir(), "secret.txt")
	writeFile(t, path, "secret\n")
	err := os.Chmod(path, 0o000)
	if err != nil {
		t.Fatalf("error changing permissions: %v", err)
	}

	prog, err := parser.ParseProgram([]byte(`BEGIN { print (getline line <"`+path+`"), line }`), nil)
	if err != nil {
		t.Fatalf("error parsing: %v", err)
	}
	output := new(bytes.Buffer)
	config := interp.Config{
		Stdin:  strings.NewReader(""),
		Output: output,
		Error:  io.Discard,
	}
	status, err := interp.ExecProgram(prog, &config)
	if err != nil {
		t.Fatalf("error executing: %v", err)
	}
	if status != 0 {
		t.Fatalf("expected status 0, got %d", status)
	}
	expected := "-1 \n"
	normalized := normalizeNewlines(output.String())
	if normalized != expected {
		t.Fatalf("expected output %q, got %q", expected, normalized)
	}
}

type sliceReader struct {
	reads []string
}

func (r *sliceReader) Read(buf []byte) (int, error) {
	if len(r.reads) == 0 {
		return 0, io.EOF
	}
	n := copy(buf, r.reads[0])
	if n < len(r.reads[0]) {
		r.reads[0] = r.reads[0][:len(buf)]
	} else {
		r.reads = r.reads[1:]
	}
	return n, nil
}

func benchmarkProgram(b *testing.B, funcs map[string]any,
	input, expected, srcFormat string, args ...any,
) {
	b.StopTimer()
	src := fmt.Sprintf(srcFormat, args...)
	parserConfig := &parser.ParserConfig{
		Funcs: funcs,
	}
	prog, err := parser.ParseProgram([]byte(src), parserConfig)
	if err != nil {
		b.Fatalf("error parsing %s: %v", b.Name(), err)
	}
	outBuf := &bytes.Buffer{}
	config := &interp.Config{
		Stdin:  strings.NewReader(input),
		Output: outBuf,
		Error:  io.Discard,
		Funcs:  funcs,
	}
	b.StartTimer()
	_, err = interp.ExecProgram(prog, config)
	b.StopTimer()
	if err != nil {
		b.Fatalf("error interpreting %s: %v", b.Name(), err)
	}
	if expected != "" {
		expected += "\n"
	}
	outStr := strings.ReplaceAll(outBuf.String(), "\r\n", "\n")
	if outStr != expected {
		b.Fatalf("expected/got:\n%q\n%q", expected, outStr)
	}
}

func BenchmarkGlobalVars(b *testing.B) {
	benchmarkProgram(b, nil, "", "a 1", `
BEGIN {
  for (i = 0; i < %d; i++) {
  	x = 1; y = "a"; t = x; x = y; y = t
  	x = 1; y = "a"; t = x; x = y; y = t
  	x = 1; y = "a"; t = x; x = y; y = t
  	x = 1; y = "a"; t = x; x = y; y = t
  	x = 1; y = "a"; t = x; x = y; y = t
  }
  print x, y
}
`, b.N)
}

func BenchmarkLocalVars(b *testing.B) {
	benchmarkProgram(b, nil, "", "b 2", `
function f(i, x, y, t) {
  for (i = 0; i < %d; i++) {
  	x = 2; y = "b"; t = x; x = y; y = t
  	x = 2; y = "b"; t = x; x = y; y = t
  	x = 2; y = "b"; t = x; x = y; y = t
  	x = 2; y = "b"; t = x; x = y; y = t
  	x = 2; y = "b"; t = x; x = y; y = t
  }
  print x, y
}

BEGIN {
  f()
}
`, b.N)
}

func BenchmarkIncrDecr(b *testing.B) {
	benchmarkProgram(b, nil, "", "0 10", `
BEGIN {
  for (i = 0; i < %d; i++) {
  	x++; x++; x++; x++; x++; x++; x++; x++; x++; x++
  	y = x
  	x--; x--; x--; x--; x--; x--; x--; x--; x--; x--
  }
  print x, y
}
`, b.N)
}

func BenchmarkSimpleBuiltins(b *testing.B) {
	benchmarkProgram(b, nil, "", "", `
BEGIN {
  for (i = 0; i < %d; i++) {
  	sin(0); cos(0); exp(0); log(1); sqrt(2); int("x");
  	sin(0); cos(0); exp(0); log(1); sqrt(2); int("x");
  	sin(0); cos(0); exp(0); log(1); sqrt(2); int("x");
  	sin(0); cos(0); exp(0); log(1); sqrt(2); int("x");
  	sin(0); cos(0); exp(0); log(1); sqrt(2); int("x");
  }
}
`, b.N)
}

func BenchmarkBuiltinMatch(b *testing.B) {
	benchmarkProgram(b, nil, "", "21", `
BEGIN {
  s = "The quick brown fox jumps over the lazy dog"
  for (i = 0; i < %d; i++) {
  	match(s, /j[a-z]+p/); match(s, /j[a-z]+p/)
  	match(s, /j[a-z]+p/); match(s, /j[a-z]+p/)
  	match(s, /j[a-z]+p/); match(s, /j[a-z]+p/)
  	match(s, /j[a-z]+p/); match(s, /j[a-z]+p/)
  	match(s, /j[a-z]+p/); x = match(s, /j[a-z]+p/)
  }
  print x
}
`, b.N)
}

func BenchmarkBuiltinLength(b *testing.B) {
	benchmarkProgram(b, nil, "", "134", `
BEGIN {
  s = "The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog."
  for (i = 0; i < %d; i++) {
  	length(s); length(s); length(s); length(s); length(s);
  	length(s); length(s); length(s); length(s); length(s);
  	length(s); length(s); length(s); length(s); length(s);
  	length(s); length(s); length(s); length(s); length(s);
  	length(s); length(s); length(s); length(s); x = length(s);
  }
  print x
}
`, b.N)
}

func BenchmarkBuiltinIndex(b *testing.B) {
	benchmarkProgram(b, nil, "", "134", `
BEGIN {
  s = "The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog!?!"
  for (i = 0; i < %d; i++) {
  	index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!")
  	index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!")
  	index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!")
  	index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!")
  	index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); index(s, "!?!"); x = index(s, "!?!")
  }
  print x
}
`, b.N)
}

func BenchmarkBuiltinSubstr(b *testing.B) {
	benchmarkProgram(b, nil, "", " brown fox", `
BEGIN {
  s = "The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog!?!"
  for (i = 0; i < %d; i++) {
  	substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10)
  	substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10)
  	substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10)
  	substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10)
  	substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); substr(s, 100, 10); x = substr(s, 100, 10)
  }
  print x
}
`, b.N)
}

func BenchmarkBuiltinSplitSpace(b *testing.B) {
	benchmarkProgram(b, nil, "", "27", `
BEGIN {
  s = "The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog!?!"
  for (i = 0; i < %d; i++) {
  	split(s, a, " "); split(s, a, " "); split(s, a, " ")
  	split(s, a, " "); split(s, a, " "); split(s, a, " ")
  	split(s, a, " "); split(s, a, " "); split(s, a, " ")
  	split(s, a, " "); split(s, a, " "); split(s, a, " ")
  	split(s, a, " "); split(s, a, " "); split(s, a, " ")
  }
  for (k in a) n++
  print n
}
`, b.N)
}

func BenchmarkBuiltinSplitRegex(b *testing.B) {
	benchmarkProgram(b, nil, "", "22", `
BEGIN {
  s = "a fox ab fax abc fix a fox ab fax abc fix a fox ab fax abc fix a fox ab fax abc fix a fox ab fax abc fix a fox ab fax abc fix a fox ab fax abc fix"
  for (i = 0; i < %d; i++) {
  	split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x")
  	split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x")
  	split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x")
  	split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x")
  	split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x"); split(s, a, "f[a-z]x")
  }
  for (k in a) n++
  print n
}
`, b.N)
}

func BenchmarkBuiltinSub(b *testing.B) {
	benchmarkProgram(b, nil, "", "1 164", `
BEGIN {
  for (i = 0; i < %d; i++) {
    s = "The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog."
  	sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s)
  	sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s)
  	sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s)
  	sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s)
  	sub(/f[a-z]x/, "foxes", s); sub(/f[a-z]x/, "foxes", s); x = sub(/f[a-z]x/, "foxes", s)
  }
  print x, length(s)
}
`, b.N)
}

func BenchmarkBuiltinSubAmpersand(b *testing.B) {
	benchmarkProgram(b, nil, "", "1 164", `
BEGIN {
  for (i = 0; i < %d; i++) {
    s = "The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog."
  	sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s)
  	sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s)
  	sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s)
  	sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s)
  	sub(/f[a-z]x/, "&es", s); sub(/f[a-z]x/, "&es", s); x = sub(/f[a-z]x/, "&es", s)
  }
  print x, length(s)
}
`, b.N)
}

func BenchmarkBuiltinGsub(b *testing.B) {
	benchmarkProgram(b, nil, "", "3 224", `
BEGIN {
  for (i = 0; i < %d; i++) {
    s = "The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog."
  	gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s)
  	gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s)
  	gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s)
  	gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s)
  	gsub(/f[a-z]x/, "foxes", s); gsub(/f[a-z]x/, "foxes", s); x = gsub(/f[a-z]x/, "foxes", s)
  }
  print x, length(s)
}
`, b.N)
}

func BenchmarkBuiltinGsubAmpersand(b *testing.B) {
	benchmarkProgram(b, nil, "", "3 224", `
BEGIN {
  for (i = 0; i < %d; i++) {
    s = "The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog. The quick brown fox jumps over the lazy dog."
  	gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s)
  	gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s)
  	gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s)
  	gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s)
  	gsub(/f[a-z]x/, "&es", s); gsub(/f[a-z]x/, "&es", s); x = gsub(/f[a-z]x/, "&es", s)
  }
  print x, length(s)
}
`, b.N)
}

func BenchmarkBuiltinSprintf(b *testing.B) {
	benchmarkProgram(b, nil, "", "A 123   foo 3.14", `
BEGIN {
  x = "foo"
  y = 3.14159
  for (i = 0; i < %d; i++) {
  	sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y)
  	sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y)
  	sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y)
  	sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y)
  	sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y); s = sprintf("%%c %%d %%5s %%.3g", 65, 123, x, y)
  }
  print s
}
`, b.N)
}

func BenchmarkRecursiveFunc(b *testing.B) {
	benchmarkProgram(b, nil, "", "55", `
function fib(n) {
  if (n <= 2) {
    return 1
  }
  return fib(n-1) + fib(n-2)
}

BEGIN {
  for (i = 0; i < %d; i++) {
    res = fib(10)
  }
  print res
}
`, b.N)
}

func BenchmarkFuncCall(b *testing.B) {
	benchmarkProgram(b, nil, "", "75", `
function add(a, b) {
  return a + b
}

BEGIN {
  for (i = 0; i < %d; i++) {
    sum = add(0, add(1, add(2, add(3, add(4, 5)))))
    sum = add(sum, add(1, add(2, add(3, add(4, 5)))))
    sum = add(sum, add(1, add(2, add(3, add(4, 5)))))
    sum = add(sum, add(1, add(2, add(3, add(4, 5)))))
    sum = add(sum, add(1, add(2, add(3, add(4, 5)))))
  }
  print sum
}
`, b.N)
}

func BenchmarkNativeFunc(b *testing.B) {
	funcs := map[string]any{
		"add": func(a, b float64) float64 { return a + b },
	}
	benchmarkProgram(b, funcs, "", "75", `
BEGIN {
  for (i = 0; i < %d; i++) {
    sum = add(0, add(1, add(2, add(3, add(4, 5)))))
    sum = add(sum, add(1, add(2, add(3, add(4, 5)))))
    sum = add(sum, add(1, add(2, add(3, add(4, 5)))))
    sum = add(sum, add(1, add(2, add(3, add(4, 5)))))
    sum = add(sum, add(1, add(2, add(3, add(4, 5)))))
  }
  print sum
}
`, b.N)
}

func BenchmarkForLoop(b *testing.B) {
	benchmarkProgram(b, nil, "", "", `
BEGIN {
  for (i = 0; i < %d; i++) {
  	for (j = 0; j < 100; j++);
  }
}
`, b.N)
}

func BenchmarkForInLoop(b *testing.B) {
	benchmarkProgram(b, nil, "", "", `
BEGIN {
  for (j = 0; j < 100; j++) {
  	a[j] = j
  }
  for (i = 0; i < %d; i++) {
    for (k in a);
  }
}
`, b.N)
}

func BenchmarkIfStatement(b *testing.B) {
	benchmarkProgram(b, nil, "", "0", `
BEGIN {
  c = 1
  d = 0
  for (i = 0; i < %d; i++) {
  	if (c) { x = 1 } else { x = 0 }
  	if (c) { x = 1 } else { x = 0 }
  	if (c) { x = 1 } else { x = 0 }
  	if (d) { x = 1 } else { x = 0 }
  	if (d) { x = 1 } else { x = 0 }
  	if (d) { x = 1 } else { x = 0 }
  }
  print x
}
`, b.N)
}

func BenchmarkCondExpr(b *testing.B) {
	benchmarkProgram(b, nil, "", "0", `
BEGIN {
  c = 1
  d = 0
  for (i = 0; i < %d; i++) {
  	x = c ? 1 : 0
  	x = c ? 1 : 0
  	x = c ? 1 : 0
  	x = d ? 1 : 0
  	x = d ? 1 : 0
  	x = d ? 1 : 0
  }
  print x
}
`, b.N)
}

func BenchmarkSimplePattern(b *testing.B) {
	b.StopTimer()
	inputLines := []string{}
	expectedLines := []string{}
	for i := 0; i < b.N; i++ {
		if i != 0 && i%2 == 0 {
			line := fmt.Sprintf("%d", i)
			inputLines = append(inputLines, line)
			expectedLines = append(expectedLines, line)
		} else {
			inputLines = append(inputLines, "")
		}
	}
	input := strings.Join(inputLines, "\n")
	expected := strings.Join(expectedLines, "\n")
	benchmarkProgram(b, nil, input, expected, "$0")
}

func BenchmarkGetField(b *testing.B) {
	b.StopTimer()
	inputLines := []string{}
	expectedLines := []string{}
	for i := 1; i < b.N+1; i++ {
		inputLines = append(inputLines, fmt.Sprintf("%d %d %d", i, i*2, i*3))
		expectedLines = append(expectedLines, fmt.Sprintf("%d %d", i, i*3))
	}
	input := strings.Join(inputLines, "\n")
	expected := strings.Join(expectedLines, "\n")
	benchmarkProgram(b, nil, input, expected, "{ print $1, $3 }")
}

func BenchmarkSingleByteFS(b *testing.B) {
	b.StopTimer()
	b.ReportAllocs()
	input := strings.Repeat("a,b,c,d,e,f,g,h\n", b.N)
	benchmarkProgram(b, nil, input, fmt.Sprint(8*b.N), `BEGIN { FS="," } { n += NF } END { print n }`)
}

func BenchmarkSetField(b *testing.B) {
	benchmarkProgram(b, nil, "1 2 3", "one 2 three", `
{
  for (i = 0; i < %d; i++) {
    $1 = "one"; $3 = "three"
    $1 = "one"; $3 = "three"
    $1 = "one"; $3 = "three"
    $1 = "one"; $3 = "three"
    $1 = "one"; $3 = "three"
  }
}
END {
	print $0
}
`, b.N)
}

func BenchmarkRegexMatch(b *testing.B) {
	benchmarkProgram(b, nil, "", "1", `
BEGIN {
  s = "The quick brown fox jumps over the lazy dog"
  for (i = 0; i < %d; i++) {
  	x = s ~ /j[a-z]+p/
  	x = s ~ /j[a-z]+p/
  	x = s ~ /j[a-z]+p/
  	x = s ~ /j[a-z]+p/
  	x = s ~ /j[a-z]+p/
  }
  print x
}
`, b.N)
}

func BenchmarkBinaryOperators(b *testing.B) {
	benchmarkProgram(b, nil, "", "5.0293", `
BEGIN {
  for (i = 0; i < %d; i++) {
    res = (1+2*3/4^5) + (1+2*3/4^5) + (1+2*3/4^5) + (1+2*3/4^5) + (1+2*3/4^5)
  }
  print res
}
`, b.N)
}

func BenchmarkConcatTwo(b *testing.B) {
	b.StopTimer()
	benchmarkProgram(b, nil, "", "20", `
BEGIN {
  x = "0123456789"
  for (i = 0; i < %d; i++) {
    y = x x
  }
  print length(y)
}
`, b.N)
}

func BenchmarkConcatSmall(b *testing.B) {
	b.StopTimer()
	benchmarkProgram(b, nil, "", "100", `
BEGIN {
  x = "0123456789"
  for (i = 0; i < %d; i++) {
  	y = x x x x x x x x x x
  }
  print length(y)
}
`, b.N)
}

func BenchmarkConcatLarge(b *testing.B) {
	b.StopTimer()
	benchmarkProgram(b, nil, "", "1000000", `
BEGIN {
  x = "0123456789012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789"
  for (i = 0; i < %d; i++) {
  	y = x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x \
  	    x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x x
    z = y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y \
        y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y y
  }
  print length(z)
}
`, b.N)
}

func BenchmarkComparisons(b *testing.B) {
	b.StopTimer()
	benchmarkProgram(b, nil, "", "1", `
BEGIN {
  for (i = 0; i < %d; i++) {
  	x = ((((((1 < 2) <= 3) > 4) >= 5) == 6) != 7)
  	x = ((((((1 < 2) <= 3) > 4) >= 5) == 6) != 7)
  	x = ((((((1 < 2) <= 3) > 4) >= 5) == 6) != 7)
  }
  print x
}
`, b.N)
}

func BenchmarkArrayOperations(b *testing.B) {
	b.StopTimer()
	benchmarkProgram(b, nil, "", "243", `
BEGIN {
  for (i = 0; i < %d; i++) {
  	a[0] = 1
  	a[0] = a[0] + a[0] + a[0]
  	a[0] = a[0] + a[0] + a[0]
  	a[0] = a[0] + a[0] + a[0]
  	a[0] = a[0] + a[0] + a[0]
  	a[0] = a[0] + a[0] + a[0]
  }
  print a[0]
}
`, b.N)
}

func BenchmarkAssign(b *testing.B) {
	b.StopTimer()
	benchmarkProgram(b, nil, "", "0 1 2 3 4", `
BEGIN {
  for (i = 0; i < %d; i++) {
  	v=0; w=1; x=2; y=3; z=4
  	v=0; w=1; x=2; y=3; z=4
  	v=0; w=1; x=2; y=3; z=4
  	v=0; w=1; x=2; y=3; z=4
  	v=0; w=1; x=2; y=3; z=4
  }
  print v, w, x, y, z
}
`, b.N)
}

func BenchmarkAugAssign(b *testing.B) {
	b.StopTimer()
	benchmarkProgram(b, nil, "", "5 -9 729 32 3.0536 2", `
BEGIN {
  for (i = 0; i < %d; i++) {
  	a = 0; b = 1; c = 3; d = 1024; e = 2; f = 14
  	a += 1; b -= 2; c *= 3; d /= 2; e ^= 1.1; f %%= 6
  	a += 1; b -= 2; c *= 3; d /= 2; e ^= 1.1; f %%= 6
  	a += 1; b -= 2; c *= 3; d /= 2; e ^= 1.1; f %%= 6
  	a += 1; b -= 2; c *= 3; d /= 2; e ^= 1.1; f %%= 6
  	a += 1; b -= 2; c *= 3; d /= 2; e ^= 1.1; f %%= 6
  }
  print a, b, c, d, e, f
}
`, b.N)
}

func BenchmarkPrint(b *testing.B) {
	b.StopTimer()
	src := fmt.Sprintf(`
BEGIN {
  for (i = 0; i < %d; i++) {
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
    print i, "foo", i, "bar"
  }
}
`, b.N)

	prog, err := parser.ParseProgram([]byte(src), nil)
	if err != nil {
		b.Fatalf("parse error: %v", err)
	}
	b.StartTimer()
	_, err = interp.ExecProgram(prog, &interp.Config{
		Output:  io.Discard,
		Environ: []string{},
	})
	b.StopTimer()
	if err != nil {
		b.Fatalf("execute error: %v", err)
	}
}

func BenchmarkPrintf(b *testing.B) {
	b.StopTimer()
	src := fmt.Sprintf(`
BEGIN {
  for (i = 0; i < %d; i++) {
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
    printf "%%d %%s %%d %%s\n", i, "foo", i, "bar"
  }
}
`, b.N)

	prog, err := parser.ParseProgram([]byte(src), nil)
	if err != nil {
		b.Fatalf("parse error: %v", err)
	}
	b.StartTimer()
	_, err = interp.ExecProgram(prog, &interp.Config{
		Output:  io.Discard,
		Environ: []string{},
	})
	b.StopTimer()
	if err != nil {
		b.Fatalf("execute error: %v", err)
	}
}

func BenchmarkRepeatExecProgram(b *testing.B) {
	prog, err := parser.ParseProgram([]byte(`BEGIN {}`), nil)
	if err != nil {
		b.Fatalf("parse error: %v", err)
	}
	config := interp.Config{
		Output:  io.Discard,
		Environ: []string{},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := interp.ExecProgram(prog, &config)
		if err != nil {
			b.Fatalf("execute error: %v", err)
		}
	}
}

func BenchmarkRepeatNew(b *testing.B) {
	prog, err := parser.ParseProgram([]byte(`BEGIN {}`), nil)
	if err != nil {
		b.Fatalf("parse error: %v", err)
	}
	p, err := interp.New(prog)
	if err != nil {
		b.Fatalf("interp.New error: %v", err)
	}
	config := interp.Config{
		Output:  io.Discard,
		Environ: []string{},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := p.Execute(&config)
		if err != nil {
			b.Fatalf("execute error: %v", err)
		}
	}
}

func BenchmarkRepeatIOExecProgram(b *testing.B) {
	prog, err := parser.ParseProgram([]byte(`{ for (i=1; i<=NF; i++) print $i }`), nil)
	if err != nil {
		b.Fatalf("parse error: %v", err)
	}
	inputStr := "foo bar\nbazz\n"
	input := strings.NewReader(inputStr)
	var output bytes.Buffer
	config := interp.Config{
		Stdin:   input,
		Output:  &output,
		Environ: []string{},
	}
	expected := "foo\nbar\nbazz\n"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		input.Reset(inputStr)
		output.Reset()
		_, err := interp.ExecProgram(prog, &config)
		if err != nil {
			b.Fatalf("execute error: %v", err)
		}
		if output.String() != expected {
			b.Fatalf("expected/got:\n%q\n%q", expected, output.String())
		}
	}
}

func BenchmarkRepeatIONew(b *testing.B) {
	prog, err := parser.ParseProgram([]byte(`{ for (i=1; i<=NF; i++) print $i }`), nil)
	if err != nil {
		b.Fatalf("parse error: %v", err)
	}
	p, err := interp.New(prog)
	if err != nil {
		b.Fatalf("interp.New error: %v", err)
	}
	inputStr := "foo bar\nbazz\n"
	input := strings.NewReader(inputStr)
	var output bytes.Buffer
	config := interp.Config{
		Stdin:   input,
		Output:  &output,
		Environ: []string{},
	}
	expected := "foo\nbar\nbazz\n"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		input.Reset(inputStr)
		output.Reset()
		_, err := p.Execute(&config)
		if err != nil {
			b.Fatalf("execute error: %v", err)
		}
		if output.String() != expected {
			b.Fatalf("expected/got:\n%q\n%q", expected, output.String())
		}
	}
}

func BenchmarkCSVInputGoAWK(b *testing.B) {
	b.StopTimer()
	s := 0
	var inputLines []string
	for i := 0; i < b.N; i++ {
		s += i
		inputLines = append(inputLines, fmt.Sprintf(`%d,foo,Bob Smith,"foo,bar,baz",email@example.com`, i))
	}
	input := strings.Join(inputLines, "\n")
	expected := fmt.Sprintf("%d", s)
	src := `BEGIN { INPUTMODE="csv" } { s += $1 } END { print s }`
	benchmarkProgram(b, nil, input, expected, src)
}

func BenchmarkCSVInputReader(b *testing.B) {
	b.StopTimer()
	s := 0
	var inputLines []string
	for i := 0; i < b.N; i++ {
		s += i
		inputLines = append(inputLines, fmt.Sprintf(`%d,foo,Bob Smith,"foo,bar,baz",email@example.com`, i))
	}
	input := strings.Join(inputLines, "\n")
	reader := csv.NewReader(strings.NewReader(input))
	total := 0
	b.StartTimer()
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			b.Fatalf("read error: %v", err)
		}
		v, _ := strconv.Atoi(record[0])
		total += v
	}
	if s != total {
		b.Fatalf("expected %d, got %d", s, total)
	}
}

func BenchmarkCSVOutputGoAWK(b *testing.B) {
	b.StopTimer()
	var expectedLines []string
	for i := 0; i < b.N; i++ {
		expectedLines = append(expectedLines, fmt.Sprintf(`%d,foo,Bob Smith,"foo,bar,baz",email@example.com`, i))
	}
	expected := strings.Join(expectedLines, "\n")
	benchmarkProgram(b, nil, "", expected, `
BEGIN {
	OUTPUTMODE = "csv";
	for (i=0; i<%d; i++)
		print i, "foo", "Bob Smith", "foo,bar,baz", "email@example.com"
}
`, b.N)
}

func BenchmarkCSVOutputWriter(b *testing.B) {
	b.StopTimer()
	var expectedLines []string
	for i := 0; i < b.N; i++ {
		expectedLines = append(expectedLines, fmt.Sprintf(`%d,foo,Bob Smith,"foo,bar,baz",email@example.com`, i))
	}
	expected := strings.Join(expectedLines, "\n") + "\n"
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		err := writer.Write([]string{strconv.Itoa(i), "foo", "Bob Smith", "foo,bar,baz", "email@example.com"})
		if err != nil {
			b.Fatalf("write error: %v", err)
		}
	}
	writer.Flush()
	b.StopTimer()
	output := buf.String()
	if output != expected {
		b.Fatalf("expected/got:\n%q\n%q\n", expected, output)
	}
}

func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}
