// Call native Go functions; helpers for some builtin function calls.

package interp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/benhoyt/goawk/internal/resolver"
	"github.com/benhoyt/goawk/lexer"
)

// Call native-defined function with given name and arguments, return
// its return value (or null value if it doesn't return anything).
func (p *interp) callNative(index int, args []value) (value, error) {
	f := p.nativeFuncs[index]
	minIn := len(f.in) // Minimum number of args we should pass
	var variadicType reflect.Type
	if f.isVariadic {
		variadicType = f.in[len(f.in)-1].Elem()
		minIn--
	}

	// Build list of args to pass to function
	values := make([]reflect.Value, 0, 7) // up to 7 args won't require heap allocation
	for i, a := range args {
		var argType reflect.Type
		if !f.isVariadic || i < len(f.in)-1 {
			argType = f.in[i]
		} else {
			// Final arg(s) when calling a variadic are all of this type
			argType = variadicType
		}
		values = append(values, p.toNative(a, argType))
	}
	// Use zero value for any unspecified args
	for i := len(args); i < minIn; i++ {
		values = append(values, reflect.Zero(f.in[i]))
	}

	// Call Go function, determine return value
	outs := f.value.Call(values)
	switch len(outs) {
	case 0:
		// No return value, return null value to AWK
		return null(), nil
	case 1:
		// Single return value
		return fromNative(outs[0]), nil
	case 2:
		// Two-valued return of (scalar, error)
		if !outs[1].IsNil() {
			return null(), outs[1].Interface().(error)
		}
		return fromNative(outs[0]), nil
	default:
		// Should never happen (checked at parse time)
		panic(fmt.Sprintf("unexpected number of return values: %d", len(outs)))
	}
}

// Convert from an AWK value to a native Go value
func (p *interp) toNative(v value, typ reflect.Type) reflect.Value {
	var native reflect.Value

	switch typ.Kind() {
	case reflect.Bool:
		native = reflect.ValueOf(v.boolean())
	case reflect.Int:
		native = reflect.ValueOf(int(v.num()))
	case reflect.Int8:
		native = reflect.ValueOf(int8(v.num()))
	case reflect.Int16:
		native = reflect.ValueOf(int16(v.num()))
	case reflect.Int32:
		native = reflect.ValueOf(int32(v.num()))
	case reflect.Int64:
		native = reflect.ValueOf(int64(v.num()))
	case reflect.Uint:
		native = reflect.ValueOf(uint(int64(v.num())))
	case reflect.Uint8:
		native = reflect.ValueOf(uint8(int64(v.num())))
	case reflect.Uint16:
		native = reflect.ValueOf(uint16(int64(v.num())))
	case reflect.Uint32:
		native = reflect.ValueOf(uint32(int64(v.num())))
	case reflect.Uint64:
		native = reflect.ValueOf(uint64(int64(v.num())))
	case reflect.Float32:
		native = reflect.ValueOf(float32(v.num()))
	case reflect.Float64:
		native = reflect.ValueOf(v.num())
	case reflect.String:
		native = reflect.ValueOf(p.toString(v))
	case reflect.Slice:
		if typ.Elem().Kind() != reflect.Uint8 {
			// Shouldn't happen: prevented by checkNativeFunc
			panic(fmt.Sprintf("unexpected argument slice: %s", typ.Elem().Kind()))
		}
		native = reflect.New(typ).Elem()
		native.SetBytes([]byte(p.toString(v)))
	default:
		// Shouldn't happen: prevented by checkNativeFunc
		panic(fmt.Sprintf("unexpected argument type: %s", typ.Kind()))
	}

	if native.Type() != typ {
		// Convert concrete type to named Go type if needed
		native = native.Convert(typ)
	}
	return native
}

// Convert from a native Go value to an AWK value
func fromNative(v reflect.Value) value {
	switch v.Kind() {
	case reflect.Bool:
		return boolean(v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return num(float64(v.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return num(float64(v.Uint()))
	case reflect.Float32, reflect.Float64:
		return num(v.Float())
	case reflect.String:
		return str(v.String())
	case reflect.Slice:
		if v.Type().Elem().Kind() != reflect.Uint8 {
			// Shouldn't happen: prevented by checkNativeFunc
			panic(fmt.Sprintf("unexpected return slice: %s", v.Type().Elem().Kind()))
		}
		return str(string(v.Bytes()))
	default:
		// Shouldn't happen: prevented by checkNativeFunc
		panic(fmt.Sprintf("unexpected return type: %s", v.Kind()))
	}
}

// Used for caching native function type information on init
type nativeFunc struct {
	isVariadic bool
	in         []reflect.Type
	value      reflect.Value
}

// Check and initialize native functions
func (p *interp) initNativeFuncs(funcs map[string]any) error {
	for name, f := range funcs {
		err := checkNativeFunc(name, f)
		if err != nil {
			return err
		}
	}

	// Sort functions by name, then use those indexes to build slice
	// (this has to match how the parser sets the indexes).
	names := make([]string, 0, len(funcs))
	for name := range funcs {
		names = append(names, name)
	}
	sort.Strings(names)
	p.nativeFuncs = make([]nativeFunc, len(names))
	for i, name := range names {
		f := funcs[name]
		typ := reflect.TypeOf(f)
		in := make([]reflect.Type, typ.NumIn())
		for j := 0; j < len(in); j++ {
			in[j] = typ.In(j)
		}
		p.nativeFuncs[i] = nativeFunc{
			isVariadic: typ.IsVariadic(),
			in:         in,
			value:      reflect.ValueOf(f),
		}
	}
	return nil
}

// Got this trick from the Go stdlib text/template source
var errorType = reflect.TypeOf((*error)(nil)).Elem()

// Check that native function with given name is okay to call from
// AWK, return an *interp.Error if not. This checks that f is actually
// a function, and that its parameter and return types are good.
func checkNativeFunc(name string, f any) error {
	if lexer.KeywordToken(name) != lexer.ILLEGAL {
		return newError("can't use keyword %q as native function name", name)
	}

	typ := reflect.TypeOf(f)
	if typ.Kind() != reflect.Func {
		return newError("native function %q is not a function", name)
	}
	for i := 0; i < typ.NumIn(); i++ {
		param := typ.In(i)
		if typ.IsVariadic() && i == typ.NumIn()-1 {
			param = param.Elem()
		}
		if !validNativeType(param) {
			return newError("native function %q param %d is not int or string", name, i)
		}
	}

	switch typ.NumOut() {
	case 0:
		// No return value is fine
	case 1:
		// Single scalar return value is fine
		if !validNativeType(typ.Out(0)) {
			return newError("native function %q return value is not int or string", name)
		}
	case 2:
		// Returning (scalar, error) is handled too
		if !validNativeType(typ.Out(0)) {
			return newError("native function %q first return value is not int or string", name)
		}
		if typ.Out(1) != errorType {
			return newError("native function %q second return value is not an error", name)
		}
	default:
		return newError("native function %q returns more than two values", name)
	}
	return nil
}

// Return true if typ is a valid parameter or return type.
func validNativeType(typ reflect.Type) bool {
	switch typ.Kind() {
	case reflect.Bool:
		return true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	case reflect.Float32, reflect.Float64:
		return true
	case reflect.String:
		return true
	case reflect.Slice:
		// Only allow []byte (convert to string in AWK)
		return typ.Elem().Kind() == reflect.Uint8
	default:
		return false
	}
}

// Guts of the split() function
func (p *interp) split(s string, scope resolver.Scope, index int, sep string, sepIsRegex bool, mode IOMode) (int, error) {
	var parts []string
	switch {
	case mode == CSVMode || mode == TSVMode:
		// Set up for parsing a CSV/TSV record
		splitter := csvSplitter{
			separator: p.csvInputConfig.Separator,
			sepLen:    utf8.RuneLen(p.csvInputConfig.Separator),
			comment:   p.csvInputConfig.Comment,
			fields:    &parts,
		}
		scanner := bufio.NewScanner(strings.NewReader(s))
		scanner.Split(splitter.scan)
		if p.splitBuffer == nil {
			p.splitBuffer = make([]byte, inputBufSize)
		}
		scanner.Buffer(p.splitBuffer, maxRecordLength)

		// Parse one record. Errors shouldn't happen, but if there is one,
		// len(parts) will be 0.
		scanner.Scan()
	case !sepIsRegex && sep == " ":
		parts = strings.Fields(s)
	case s == "":
		// Leave parts 0 length on empty string
	case sep == "" || (!sepIsRegex && utf8.RuneCountInString(sep) == 1):
		parts = strings.Split(s, sep)
	default:
		re, err := p.compileRegex(sep)
		if err != nil {
			return 0, err
		}
		parts = splitOnRegex(nil, s, re)
	}
	array := make(map[string]value, len(parts))
	for i, part := range parts {
		array[strconv.Itoa(i+1)] = numStr(part)
	}
	p.arrays[p.arrayIndex(scope, index)] = array
	return len(array), nil
}

// Guts of the sub() and gsub() functions
func (p *interp) sub(regex, repl, in string, global bool) (out string, num int, err error) {
	re, err := p.compileRegex(regex)
	if err != nil {
		return "", 0, err
	}
	// A replacement without & or \ is the same for every match.
	literal := !strings.ContainsAny(repl, "&\\")
	count := 0
	replace := func(s string) string {
		count++
		if literal {
			return repl
		}
		// Handle & (ampersand) properly in replacement string
		r := make([]byte, 0, 64) // Up to 64 byte replacement won't require heap allocation
		for i := 0; i < len(repl); i++ {
			switch repl[i] {
			case '&':
				r = append(r, s...)
			case '\\':
				i++
				if i < len(repl) {
					switch repl[i] {
					case '&':
						r = append(r, '&')
					case '\\':
						r = append(r, '\\')
					default:
						r = append(r, '\\', repl[i])
					}
				} else {
					r = append(r, '\\')
				}
			default:
				r = append(r, repl[i])
			}
		}
		return string(r)
	}
	if !global {
		// sub() replaces only the first match, so don't look for the others.
		loc := re.FindStringIndex(in)
		if loc == nil {
			return in, 0, nil
		}
		return in[:loc[0]] + replace(in[loc[0]:loc[1]]) + in[loc[1]:], 1, nil
	}
	out = re.ReplaceAllStringFunc(in, replace)
	return out, count, nil
}

type cachedFormat struct {
	format string
	types  []byte
}

// Parse given sprintf format string into Go format string, along with
// type conversion specifiers. Output is memoized in a simple cache
// for performance.
func (p *interp) parseFmtTypes(s string) (format string, types []byte, err error) {
	if item, ok := p.formatCache[s]; ok {
		return item.format, item.types, nil
	}

	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			out = append(out, s[i])
			continue
		}
		out = append(out, '%')
		i++
		if i >= len(s) {
			return "", nil, errors.New("expected type specifier after %")
		}
		if s[i] == '%' {
			out = append(out, '%')
			continue
		}
		dotSeen := false
		for i < len(s) && strings.IndexByte(" .-+*#0123456789", s[i]) >= 0 {
			if s[i] == '*' {
				if dotSeen {
					types = append(types, 'p') // precision
				} else {
					types = append(types, 'd') // width
				}
			}
			if s[i] == '.' {
				dotSeen = true
			}
			out = append(out, s[i])
			i++
		}
		if i >= len(s) {
			return "", nil, errors.New("expected type specifier after %")
		}
		var t byte
		switch s[i] {
		case 's':
			t = 's'
			out = append(out, 's')
		case 'd':
			t = 'd'
			out = append(out, 'd')
		case 'o', 'x', 'X':
			t = 'u'
			out = append(out, s[i])
		case 'i':
			t = 'd'
			out = append(out, 'd')
		case 'f', 'e', 'E':
			t = 'f'
			out = append(out, s[i])
		case 'g', 'G':
			t = 'f'
			// C's %g/%G default to 6 significant digits, but Go's fmt uses the
			// shortest round-trippable representation when no precision is given.
			// Inject the C default so a bare %g matches POSIX awk, gawk, etc.
			if !dotSeen {
				out = append(out, '.', '6')
			}
			out = append(out, s[i])
		case 'a':
			t = 'f'
			out = append(out, 'x')
		case 'A':
			t = 'f'
			out = append(out, 'X')
		case 'u':
			t = 'u'
			out = append(out, 'd')
		case 'c':
			t = 'c'
			out = append(out, 's')
		default:
			return "", nil, fmt.Errorf("invalid format type %q", s[i])
		}
		types = append(types, t)
	}

	// Dumb, non-LRU cache: just cache the first N formats
	format = string(out)
	if len(p.formatCache) < maxCachedFormats {
		p.formatCache[s] = cachedFormat{format, types}
	}
	return format, types, nil
}

// numFormat is a parsed CONVFMT or OFMT value. Parsing it when the special
// variable is set (rather than on every conversion) keeps number-to-string
// conversion fast in the usual case.
type numFormat struct {
	format   string // format as set by the AWK program (what getSpecial returns)
	goFormat string // equivalent Go format string (only used if isFloat)
	isFloat  bool   // format is a single float conversion, so value.str can do it
	hasStr   bool   // format includes an %s conversion (see interp.numToString)
}

// The default CONVFMT and OFMT, also used as the fallback for a format that
// value.str can't apply directly.
var defaultNumFormat = numFormat{format: "%.6g", goFormat: "%.6g", isFloat: true}

// Parse a CONVFMT or OFMT value for later use by interp.formatNum.
func (p *interp) parseNumFormat(format string) numFormat {
	goFormat, types, err := p.parseFmtTypes(format)
	if err == nil && len(types) == 1 && types[0] == 'f' {
		// A single floating-point conversion: the normal case, which
		// value.str can format directly.
		return numFormat{format: format, goFormat: goFormat, isFloat: true}
	}
	// Anything else (no conversions at all, or one that needs the number
	// converted to an integer or character, such as %d or %c) goes via sprintf.
	f := numFormat{format: format, goFormat: defaultNumFormat.goFormat}
	for _, t := range types {
		if t == 's' {
			f.hasStr = true
		}
	}
	return f
}

// Format a number using a CONVFMT or OFMT value that value.str can't apply
// directly, such as "%d" or "%c". Only called for values that actually need
// formatting (see needsNumFormat).
func (p *interp) formatNum(f numFormat, v value) string {
	s, err := p.sprintf(f.format, []value{v})
	if err != nil {
		// Format is invalid or needs more than one argument. Other AWKs
		// raise an error here; we use the format as a literal string, which
		// is what Gawk does for an invalid conversion.
		return f.format
	}
	return s
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// byteString formats itself like a plain string, except that %s width and
// precision count bytes rather than Unicode characters (which is what Go's
// fmt does). It's used for non-ASCII strings when not in chars mode, so that
// "%.1s" truncates to the first byte, like awk in the C locale. (For ASCII
// there's nothing to do: bytes and characters are the same thing.)
type byteString string

func (s byteString) Format(f fmt.State, verb rune) {
	str := string(s)
	if prec, ok := f.Precision(); ok && prec < len(str) {
		str = str[:prec]
	}
	width, ok := f.Width()
	if !ok {
		width = 0 // older Go versions (such as 1.20) can return a stale width when none was given
	}
	if width <= len(str) {
		io.WriteString(f, str)
		return
	}
	// Note that fmt reports the '0' flag even when '-' is also present, but
	// like Go's fmt (and C), zero padding only applies on the left.
	pad := " "
	if f.Flag('0') && !f.Flag('-') {
		pad = "0"
	}
	padding := strings.Repeat(pad, width-len(str))
	if f.Flag('-') {
		io.WriteString(f, str)
		io.WriteString(f, padding)
	} else {
		io.WriteString(f, padding)
		io.WriteString(f, str)
	}
}

// nonFinite formats an infinity or NaN like C's printf does for a
// floating-point conversion: "inf", "-inf" or "nan", or "INF" and "NAN" for
// the upper-case verbs, padded with spaces to the width. Go's fmt gives "+Inf",
// "-Inf" and "NaN" instead. It's also used for the integer conversions, which
// can't represent such values, so they print the same way (as gawk does).
type nonFinite float64

func (n nonFinite) Format(f fmt.State, verb rune) {
	str := "inf"
	if math.IsNaN(float64(n)) {
		str = "nan"
	}
	if verb == 'E' || verb == 'G' || verb == 'X' {
		str = strings.ToUpper(str)
	}
	switch {
	case math.Signbit(float64(n)):
		str = "-" + str
	case f.Flag('+'):
		str = "+" + str
	case f.Flag(' '):
		str = " " + str
	}
	// C pads an infinity or NaN with spaces, even with the '0' flag.
	width, ok := f.Width()
	if !ok {
		width = 0 // older Go versions (such as 1.20) can return a stale width when none was given
	}
	if f.Flag('-') {
		width = -width
	}
	fmt.Fprintf(f, "%*s", width, str)
}

// noPrecision formats its value with the flags and width it was given, but
// without the precision. sprintf uses it for a negative precision passed via
// "*", which C takes as if the precision were omitted.
type noPrecision struct {
	v any
}

func (n noPrecision) Format(f fmt.State, verb rune) {
	format := []byte{'%'}
	for _, flag := range "+-# 0" {
		if f.Flag(int(flag)) {
			format = append(format, byte(flag))
		}
	}
	if width, ok := f.Width(); ok {
		format = strconv.AppendInt(format, int64(width), 10)
	}
	if verb == 'g' || verb == 'G' {
		format = append(format, ".6"...) // C's default, see parseFmtTypes
	}
	format = append(format, byte(verb))
	fmt.Fprintf(f, string(format), n.v)
}

// Guts of sprintf() function (also used by "printf" statement)
func (p *interp) sprintf(format string, args []value) (string, error) {
	format, types, err := p.parseFmtTypes(format)
	if err != nil {
		return "", newError("format error: %s", err)
	}
	if len(types) > len(args) {
		return "", newError("format error: got %d args, expected %d", len(args), len(types))
	}
	converted := make([]any, 0, 7) // up to 7 args won't require heap allocation
	omitPrec := false
	for i, t := range types {
		a := args[i]
		var v any
		switch t {
		case 's':
			str := p.toString(a)
			if p.chars || isASCII(str) {
				v = str
			} else {
				v = byteString(str)
			}
		case 'd', 'u', 'p':
			n := a.num()
			switch {
			case t == 'p' && n < 0:
				// C (and so awk) takes a negative precision as if it were
				// omitted, but Go's fmt prints "%!(BADPREC)" for it. So pass
				// zero and format the value that follows without a precision.
				v = 0
				omitPrec = true
			case math.IsInf(n, 0) || math.IsNaN(n):
				v = nonFinite(n)
			case n < math.MinInt64 || n >= 1<<63:
				// Go's float to integer conversion is implementation-defined
				// outside the int64 range, so print such values exactly, as
				// gawk does.
				v, _ = big.NewFloat(n).Int(nil)
			case t == 'd' || t == 'p':
				v = int64(n)
			default: // 'u'
				v = uint64(int64(n))
			}
		case 'f':
			n := a.num()
			if math.IsInf(n, 0) || math.IsNaN(n) {
				v = nonFinite(n)
			} else {
				v = n
			}
		case 'c':
			var c []byte
			n, isStr := a.isTrueStr()
			if isStr {
				s := p.toString(a)
				if len(s) == 0 {
					c = []byte{0}
				} else if p.chars {
					_, size := utf8.DecodeRuneInString(s)
					c = []byte(s[:size])
				} else {
					c = []byte{s[0]}
				}
			} else {
				if p.chars {
					buf := make([]byte, utf8.UTFMax)
					size := utf8.EncodeRune(buf, rune(n))
					c = buf[:size]
				} else {
					c = []byte{byte(n)}
				}
			}
			v = c
		}
		if omitPrec && t != 'p' {
			v = noPrecision{v}
			omitPrec = false
		}
		converted = append(converted, v)
	}
	return fmt.Sprintf(format, converted...), nil
}

func substrChars(s string, pos int) string {
	// Count characters till we get to pos.
	chars := 1
	start := 0
	for start = range s {
		chars++
		if chars > pos {
			break
		}
	}
	if pos >= chars {
		start = len(s)
	}
	return s[start:]
}

func substrLengthChars(s string, pos, length int) string {
	// Count characters till we get to pos.
	chars := 1
	start := 0
	for start = range s {
		chars++
		if chars > pos {
			break
		}
	}
	if pos >= chars {
		start = len(s)
	}

	// Count characters from start till we reach length.
	chars = 0
	end := 0
	for end = range s[start:] {
		chars++
		if chars > length {
			break
		}
	}
	if length >= chars {
		end = len(s)
	} else {
		end += start
	}

	return s[start:end]
}
