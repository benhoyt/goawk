// AWK's printf and sprintf: parse a format string and format values the way
// C's printf does (and so POSIX awk, gawk, and the one true awk).
//
// We don't use Go's fmt package for this, because its verbs differ from C's
// in enough small ways (%c, %u, %i, the default %g precision, the "#" and
// "0" flags, negative precisions, inf and nan, exponent digits for %a...)
// that adapting it was more fragile than doing the job directly. Float digits
// themselves come from strconv, which does the hard part: correctly rounded
// floating-point conversion.

package interp

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// printfFormat is a parsed printf format string. Parsed formats are cached
// in interp.formatCache, so a format is only parsed once.
type printfFormat struct {
	convs []printfConv // the conversions, in order
	tail  string       // literal text after the last conversion
	nargs int          // number of arguments the conversions use, including those for '*'
}

// printfConv is one conversion specification, such as "%-*.3d", along with
// the literal text before it.
type printfConv struct {
	prefix    string // literal text before the conversion, with "%%" already unescaped
	starWidth bool   // width comes from an argument ("*")
	starPrec  bool   // precision comes from an argument (".*")
	fmtSpec
}

// fmtSpec says how to format a single value. Width and precision are -1 if
// they weren't given.
type fmtSpec struct {
	verb  byte // one of "diouxXeEfFgGaAcs"
	minus bool // '-' flag: left-justify within the width
	plus  bool // '+' flag: always print a sign for a signed conversion
	space bool // ' ' flag: print a space if there's no sign
	hash  bool // '#' flag: alternate form
	zero  bool // '0' flag: pad with zeros instead of spaces
	width int
	prec  int
}

// Maximum width or precision, the same limit Go's fmt uses. A larger one is
// an error, so that a script can't allocate a huge amount of memory by
// accident. (C has a similar limit, as glibc's printf fails with EOVERFLOW
// for a width or precision that doesn't fit in an int.)
const maxFmtWidth = 1_000_000

var errFmtWidth = errors.New("width or precision too large")

// Parse given printf format string (or fetch it from the cache).
func (p *interp) parseFormat(s string) (*printfFormat, error) {
	if format, ok := p.formatCache[s]; ok {
		return format, nil
	}
	format, err := parseFormat(s)
	if err != nil {
		return nil, err
	}
	// Dumb, non-LRU cache: just cache the first N formats
	if len(p.formatCache) < maxCachedFormats {
		p.formatCache[s] = format
	}
	return format, nil
}

func parseFormat(s string) (*printfFormat, error) {
	format := &printfFormat{}
	var lit []byte // literal text since the last conversion
	i := 0
	for i < len(s) {
		if s[i] != '%' {
			lit = append(lit, s[i])
			i++
			continue
		}
		i++
		conv := printfConv{fmtSpec: fmtSpec{width: -1, prec: -1}}

		// Flags, in any order.
	flags:
		for ; i < len(s); i++ {
			switch s[i] {
			case '-':
				conv.minus = true
			case '+':
				conv.plus = true
			case ' ':
				conv.space = true
			case '#':
				conv.hash = true
			case '0':
				conv.zero = true
			case '\'':
				// Thousands grouping: there's none in the C locale.
			default:
				break flags
			}
		}

		// Width.
		var err error
		if i < len(s) && s[i] == '*' {
			conv.starWidth = true
			i++
		} else if conv.width, i, err = parseFmtNum(s, i); err != nil {
			return nil, err
		}

		// Precision: "." on its own means zero.
		if i < len(s) && s[i] == '.' {
			i++
			if i < len(s) && s[i] == '*' {
				conv.starPrec = true
				i++
			} else if conv.prec, i, err = parseFmtNum(s, i); err != nil {
				return nil, err
			} else if conv.prec < 0 {
				conv.prec = 0
			}
		}

		// Length modifiers are meaningless in AWK, but allow them (as gawk
		// does) for those used to writing "%ld" in C. Only skip one that's
		// followed by something, so that "%z" reports 'z' as the invalid type.
		for i+1 < len(s) && strings.IndexByte("hlLqjzt", s[i]) >= 0 {
			i++
		}

		if i >= len(s) {
			return nil, errors.New("expected type specifier after %")
		}
		conv.verb = s[i]
		i++
		switch conv.verb {
		case '%':
			// Like gawk and glibc, ignore flags, width, and precision.
			lit = append(lit, '%')
			continue
		case 'd', 'i', 'o', 'u', 'x', 'X', 'e', 'E', 'f', 'F', 'g', 'G', 'a', 'A', 'c', 's':
		default:
			return nil, errors.New("invalid format type " + strconv.QuoteRune(rune(conv.verb)))
		}
		conv.prefix = string(lit)
		lit = lit[:0]
		format.convs = append(format.convs, conv)
		format.nargs++
		if conv.starWidth {
			format.nargs++
		}
		if conv.starPrec {
			format.nargs++
		}
	}
	format.tail = string(lit)
	return format, nil
}

// Parse a width or precision at s[i:], returning -1 if there are no digits.
func parseFmtNum(s string, i int) (n, end int, err error) {
	n = -1
	for ; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		if n < 0 {
			n = 0
		}
		n = n*10 + int(s[i]-'0')
		if n > maxFmtWidth {
			return 0, 0, errFmtWidth
		}
	}
	return n, i, nil
}

// Guts of sprintf() function (also used by "printf" statement)
func (p *interp) sprintf(format string, args []value) (string, error) {
	f, err := p.parseFormat(format)
	if err != nil {
		return "", newError("format error: %s", err)
	}
	if f.nargs > len(args) {
		return "", newError("format error: got %d args, expected %d", len(args), f.nargs)
	}
	s, err := p.format(f, args)
	if err != nil {
		return "", newError("format error: %s", err)
	}
	return s, nil
}

// Format args (which must have at least f.nargs values) using f.
func (p *interp) format(f *printfFormat, args []value) (string, error) {
	// Take the buffer while we use it: formatting an argument with %s can
	// convert a number with a CONVFMT such as "%d", which calls back into
	// here.
	buf := p.formatBuf[:0]
	p.formatBuf = nil

	for i := range f.convs {
		conv := &f.convs[i] // not "for _, conv := range": copying the struct is measurably slower
		buf = append(buf, conv.prefix...)
		spec := conv.fmtSpec
		if conv.starWidth {
			w, ok, err := starArg(args[0].num())
			if err != nil {
				return "", err
			}
			args = args[1:]
			if ok {
				if w < 0 {
					// A negative width is a '-' flag and a positive width.
					spec.minus = true
					w = -w
				}
				spec.width = w
			}
		}
		if conv.starPrec {
			// Like C, a negative precision (however large) is taken as if it
			// were omitted. It's truncated first, so -0.5 is a precision of 0.
			if n := args[0].num(); n > -1 {
				pr, ok, err := starArg(n)
				if err != nil {
					return "", err
				}
				if ok {
					spec.prec = pr
				}
			}
			args = args[1:]
		}
		arg := args[0]
		args = args[1:]

		switch spec.verb {
		case 's':
			buf = appendString(buf, p.toString(arg), spec, p.chars)
		case 'c':
			buf = p.appendChar(buf, arg, spec)
		case 'd', 'i', 'o', 'u', 'x', 'X':
			buf = appendInt(buf, arg.num(), spec)
		default: // 'e', 'E', 'f', 'F', 'g', 'G', 'a', 'A'
			buf = appendFloat(buf, arg.num(), spec)
		}
	}
	buf = append(buf, f.tail...)

	s := string(buf)
	if cap(buf) <= 64*1024 { // don't hang onto huge buffers
		p.formatBuf = buf
	}
	return s, nil
}

// Convert an argument for a '*' width or precision to an int (truncating
// it). A nan is taken as if the width or precision had been omitted (ok is
// false), as gawk does on x86-64 (on arm64 its nan-to-int cast gives 0).
// Like a width or precision in the format itself, it's an error if it's too
// large (including infinity).
func starArg(n float64) (v int, ok bool, err error) {
	if math.IsNaN(n) {
		return 0, false, nil
	}
	if math.Abs(n) >= maxFmtWidth+1 {
		return 0, false, errFmtWidth
	}
	return int(n), true, nil
}

// Append s formatted with %s. In chars mode, the width and precision count
// Unicode characters, otherwise bytes.
func appendString(dst []byte, s string, spec fmtSpec, chars bool) []byte {
	start := len(dst)
	n := len(s)
	if chars {
		n = 0
		for i := range s {
			if n == spec.prec {
				s = s[:i]
				break
			}
			n++
		}
	} else if spec.prec >= 0 && spec.prec < n {
		s = s[:spec.prec]
		n = spec.prec
	}
	dst = append(dst, s...)
	// Like C (and gawk), the '0' flag only applies to numeric conversions.
	return pad(dst, start, start, n, spec, false)
}

// Append the value formatted with %c: the first character of a string, or
// the character with the given code for a number. In chars mode the code is
// a Unicode code point, otherwise a byte value.
func (p *interp) appendChar(dst []byte, v value, spec fmtSpec) []byte {
	start := len(dst)
	n, isStr := v.isTrueStr()
	if isStr {
		s := p.toString(v)
		switch {
		case s == "":
			dst = append(dst, 0)
		case p.chars:
			_, size := utf8.DecodeRuneInString(s)
			dst = append(dst, s[:size]...)
		default:
			dst = append(dst, s[0])
		}
	} else {
		var code int64
		if inInt64Range(n) {
			code = int64(n)
		}
		if p.chars {
			r := utf8.RuneError
			if code >= 0 && code <= utf8.MaxRune {
				r = rune(code)
			}
			dst = utf8.AppendRune(dst, r)
		} else {
			dst = append(dst, byte(code)) // like C, keep the low 8 bits
		}
	}
	return pad(dst, start, start, 1, spec, false) // like C, %c ignores the precision and the '0' flag
}

// Append n formatted with an integer conversion: %d, %i, %o, %u, %x, or %X.
func appendInt(dst []byte, n float64, spec fmtSpec) []byte {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		// C can't represent these as an integer, so like gawk print them as
		// the floating-point conversions do.
		return appendNonFinite(dst, n, spec)
	}
	start := len(dst)
	signed := spec.verb == 'd' || spec.verb == 'i'
	if !signed {
		// Only a signed conversion has a '+' or ' ' for a positive value.
		spec.plus, spec.space = false, false
	}
	base := 10
	switch spec.verb {
	case 'o':
		base = 8
	case 'x', 'X':
		base = 16
	}

	var neg, large bool
	var u uint64
	switch {
	case !inInt64Range(n):
		// Go's float to integer conversion is implementation-defined outside
		// the int64 range, so print such values exactly, as gawk does.
		large = true
		neg = n < 0
	case signed:
		u = uint64(math.Abs(n)) // truncates toward zero
		neg = n < 0 && u != 0   // so -0.5 prints as "0", not "-0"
	default:
		u = uint64(int64(n)) // like C, a negative value wraps around
	}
	isZero := !large && u == 0

	dst = appendSign(dst, neg, spec)
	if spec.hash && base == 16 && !isZero {
		dst = append(dst, '0', spec.verb) // "0x" or "0X"
	}
	digits := len(dst)
	switch {
	case spec.prec == 0 && isZero:
		// Zero with a zero precision has no digits at all.
	case large:
		dst = appendLargeInt(dst, math.Abs(n), base)
	default:
		dst = strconv.AppendUint(dst, u, base)
	}
	if spec.verb == 'X' {
		upper(dst[digits:])
	}
	// The precision is the minimum number of digits.
	if nd := len(dst) - digits; spec.prec > nd {
		dst = insertRepeat(dst, digits, '0', spec.prec-nd)
	}
	// The alternate form of %o has a leading zero.
	if spec.hash && base == 8 && (len(dst) == digits || dst[digits] != '0') {
		dst = insertRepeat(dst, digits, '0', 1)
	}
	// With a precision, the '0' flag is ignored.
	return pad(dst, start, digits, len(dst)-start, spec, spec.zero && spec.prec < 0)
}

// Append the digits of n, an integer of at least 2^63, in base 8, 10, or 16.
func appendLargeInt(dst []byte, n float64, base int) []byte {
	if base == 10 {
		// For an integer, strconv gives the exact decimal digits.
		return strconv.AppendFloat(dst, n, 'f', 0, 64)
	}
	// Otherwise n is mant*2^exp, with exp >= 11, and the base is a power
	// of two, so the digits are those of mant (shifted to a digit
	// boundary) followed by zeros.
	frac, exp := math.Frexp(n) // n is frac*2^exp, with frac in [0.5, 1)
	mant := uint64(math.Ldexp(frac, 53))
	exp -= 53
	shift := 3 // bits per digit
	if base == 16 {
		shift = 4
	}
	dst = strconv.AppendUint(dst, mant<<(exp%shift), base)
	return insertRepeat(dst, len(dst), '0', exp/shift)
}

// Append n formatted with a floating-point conversion: %e, %E, %f, %F, %g,
// %G, %a, or %A.
func appendFloat(dst []byte, n float64, spec fmtSpec) []byte {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return appendNonFinite(dst, n, spec)
	}
	start := len(dst)
	dst = appendSign(dst, math.Signbit(n), spec)
	n = math.Abs(n)
	num := len(dst)
	prec := spec.prec
	switch spec.verb {
	case 'e', 'E', 'f', 'F':
		if prec < 0 {
			prec = 6
		}
		dst = strconv.AppendFloat(dst, n, spec.verb|0x20, prec, 64) // lower-case: strconv has no 'F'
	case 'g', 'G':
		dst = appendG(dst, n, prec, spec.hash)
	default: // 'a', 'A'
		dst = strconv.AppendFloat(dst, n, 'x', prec, 64)
		// Go always gives the exponent at least two digits, C as few as
		// possible: "0x1p+00" should be "0x1p+0".
		p := len(dst) - 4
		if dst[p] == 'p' && dst[p+2] == '0' {
			dst = append(dst[:p+2], dst[p+3])
		}
	}
	// The alternate form always has a decimal point (before any exponent).
	if spec.hash && bytes.IndexByte(dst[num:], '.') < 0 {
		expChar := byte('e')
		if spec.verb == 'a' || spec.verb == 'A' {
			expChar = 'p' // 'e' is a hex digit
		}
		end := len(dst)
		if i := bytes.IndexByte(dst[num:], expChar); i >= 0 {
			end = num + i
		}
		dst = insertRepeat(dst, end, '.', 1)
	}
	if spec.verb == 'E' || spec.verb == 'G' || spec.verb == 'A' {
		upper(dst[num:])
	}
	zeroAt := num
	if spec.verb == 'a' || spec.verb == 'A' {
		zeroAt += 2 // zeros go after the "0x"
	}
	return pad(dst, start, zeroAt, len(dst)-start, spec, spec.zero)
}

// Append n (which is finite and not negative) formatted with %g. As C
// specifies, this is %e if the exponent is less than -4 or not less than the
// precision, otherwise %f, with trailing zeros removed (unless the
// alternate form was asked for).
func appendG(dst []byte, n float64, prec int, hash bool) []byte {
	if prec < 0 {
		prec = 6
	} else if prec == 0 {
		prec = 1
	}
	if !hash {
		// strconv's 'g' follows C's rules, including removing trailing zeros.
		return strconv.AppendFloat(dst, n, 'g', prec, 64)
	}

	// The alternate form keeps trailing zeros, which strconv's 'g' removes,
	// so choose between %e and %f ourselves. The exponent is the one %e
	// gives with this precision (after rounding).
	start := len(dst)
	dst = strconv.AppendFloat(dst, n, 'e', prec-1, 64)
	e := start + bytes.LastIndexByte(dst[start:], 'e')
	exp, _ := strconv.Atoi(string(dst[e+1:])) // "+05" or "-123"
	if exp < -4 || exp >= prec {
		return dst
	}
	return strconv.AppendFloat(dst[:start], n, 'f', prec-1-exp, 64)
}

// Append an infinity or nan like C's printf does: "inf", "-inf", or "nan"
// (or "INF" and "NAN" for the upper-case verbs). Unlike Go's fmt and like C,
// it's padded with spaces even with the '0' flag.
func appendNonFinite(dst []byte, n float64, spec fmtSpec) []byte {
	start := len(dst)
	dst = appendSign(dst, math.Signbit(n), spec)
	caps := strings.IndexByte("EFGAX", spec.verb) >= 0 // upper-case verb
	switch {
	case math.IsNaN(n) && caps:
		dst = append(dst, "NAN"...)
	case math.IsNaN(n):
		dst = append(dst, "nan"...)
	case caps:
		dst = append(dst, "INF"...)
	default:
		dst = append(dst, "inf"...)
	}
	return pad(dst, start, start, len(dst)-start, spec, false)
}

// Append the sign: '-' if negative, else '+' or ' ' if those flags are given.
func appendSign(dst []byte, neg bool, spec fmtSpec) []byte {
	switch {
	case neg:
		return append(dst, '-')
	case spec.plus:
		return append(dst, '+')
	case spec.space:
		return append(dst, ' ')
	}
	return dst
}

// Pad the field in dst[start:], which is n characters wide, to the width in
// spec. A left-justified field is padded with spaces on the right; otherwise
// it's padded with zeros inserted at zeroAt (after any sign) if zero is true,
// or with spaces on the left.
func pad(dst []byte, start, zeroAt, n int, spec fmtSpec, zero bool) []byte {
	if n >= spec.width {
		return dst
	}
	count := spec.width - n
	switch {
	case spec.minus:
		return insertRepeat(dst, len(dst), ' ', count)
	case zero:
		return insertRepeat(dst, zeroAt, '0', count)
	default:
		return insertRepeat(dst, start, ' ', count)
	}
}

// Insert count copies of c into dst at index i.
func insertRepeat(dst []byte, i int, c byte, count int) []byte {
	end := len(dst)
	dst = append(dst, make([]byte, count)...) // doesn't allocate except to grow dst
	copy(dst[i+count:], dst[i:end])
	for j := i; j < i+count; j++ {
		dst[j] = c
	}
	return dst
}

func upper(b []byte) {
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 'a' + 'A'
		}
	}
}
