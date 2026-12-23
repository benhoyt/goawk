// Helpers for some builtin function calls.

package interp

import (
	"bufio"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/benhoyt/goawk/internal/resolver"
)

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

// numFormat is a parsed CONVFMT or OFMT value. Parsing it when the special
// variable is set (rather than on every conversion) keeps number-to-string
// conversion fast.
type numFormat struct {
	format string        // format as set by the AWK program (what getSpecial returns)
	parsed *printfFormat // parsed format, or nil if it's the default or can't be used
	hasStr bool          // format includes an %s conversion (see interp.numToString)
}

// The default CONVFMT and OFMT, which numToStr handles directly.
var defaultNumFormat = numFormat{format: "%.6g"}

// Parse a CONVFMT or OFMT value for later use by interp.numToString.
func (p *interp) parseNumFormat(format string) numFormat {
	f := numFormat{format: format}
	if format == defaultNumFormat.format {
		return f
	}
	parsed, err := p.parseFormat(format)
	if err != nil || parsed.nargs > 1 {
		// Format is invalid or needs more than one argument, so it's used
		// as a literal string (see interp.numToString).
		return f
	}
	f.parsed = parsed
	for _, c := range parsed.convs {
		if c.verb == 's' {
			f.hasStr = true
		}
	}
	return f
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
