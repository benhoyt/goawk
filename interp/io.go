// Input/output handling for GoAWK interpreter

package interp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/benhoyt/goawk/internal/compiler"
	"github.com/benhoyt/goawk/internal/resolver"
	"github.com/benhoyt/goawk/lexer"
)

// osFS is the default filesystem, backed by the operating system's filesystem
// relative to the process working directory. It implements WriteFS.
//
// This isn't a strictly valid fs.FS implementation, as it allows absolute paths
// and paths with "." and ".." in them (these don't satisfy fs.ValidPath).
type osFS struct{}

func (osFS) Open(name string) (fs.File, error) {
	return os.Open(name)
}

func (osFS) Create(name string) (io.WriteCloser, error) {
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
}

func (osFS) Append(name string) (io.WriteCloser, error) {
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
}

// awkFS wraps the fs.FS given by Config.FileSystem, converting AWK filenames
// to valid fs.FS paths where possible (see fsName). This means a strict
// filesystem like the one returned by os.DirFS can be used directly.
type awkFS struct {
	fsys fs.FS
}

func (f awkFS) Open(name string) (fs.File, error) {
	return f.fsys.Open(fsName(name))
}

// awkWriteFS is like awkFS, but for a filesystem that also implements WriteFS,
// so that output redirection is allowed as well as reading.
type awkWriteFS struct {
	wfs WriteFS
}

func (f awkWriteFS) Open(name string) (fs.File, error) {
	return f.wfs.Open(fsName(name))
}

func (f awkWriteFS) Create(name string) (io.WriteCloser, error) {
	return f.wfs.Create(fsName(name))
}

func (f awkWriteFS) Append(name string) (io.WriteCloser, error) {
	return f.wfs.Append(fsName(name))
}

// fsName converts an AWK filename to a valid fs.FS path if it can.
func fsName(name string) string {
	cleaned := path.Clean(name)
	if !fs.ValidPath(cleaned) {
		return name
	}
	return cleaned
}

// errCantOpen is returned by getInputScannerFile when the file can't be opened.
var errCantOpen = errors.New("can't open file")

// Print a line of output followed by a newline
func (p *interp) printLine(writer io.Writer, line string) error {
	if s, ok := writer.(*syncWriter); ok {
		// Write the whole record under one lock (see syncWriter).
		s.mu.Lock()
		defer s.mu.Unlock()
		writer = s.w
	}
	err := writeOutput(writer, line, p.newlineOutputCRLF)
	if err != nil {
		return err
	}
	return writeOutput(writer, p.outputRecordSep, p.newlineOutputCRLF)
}

// Print given arguments followed by a newline (for "print" statement).
func (p *interp) printArgs(writer io.Writer, args []value) error {
	if s, ok := writer.(*syncWriter); ok {
		// Write the whole record under one lock (see syncWriter).
		s.mu.Lock()
		defer s.mu.Unlock()
		writer = s.w
	}
	switch p.outputMode {
	case CSVMode, TSVMode:
		fields := make([]string, 0, 7) // up to 7 args won't require a heap allocation
		for _, arg := range args {
			fields = append(fields, p.toOutputString(arg))
		}
		err := p.writeCSV(writer, fields)
		if err != nil {
			return err
		}
	default:
		// Print OFS-separated args followed by ORS (usually newline).
		for i, arg := range args {
			if i > 0 {
				err := writeOutput(writer, p.outputFieldSep, p.newlineOutputCRLF)
				if err != nil {
					return err
				}
			}
			err := writeOutput(writer, p.toOutputString(arg), p.newlineOutputCRLF)
			if err != nil {
				return err
			}
		}
		err := writeOutput(writer, p.outputRecordSep, p.newlineOutputCRLF)
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *interp) writeCSV(output io.Writer, fields []string) error {
	// If output is already a *bufio.Writer (the common case), csv.NewWriter
	// will use it directly. This is not explicitly documented, but
	// csv.NewWriter calls bufio.NewWriter which calls bufio.NewWriterSize
	// with a 4KB buffer, and bufio.NewWriterSize is documented as returning
	// the underlying bufio.Writer if it's passed a large enough one.
	var flush func() error
	_, isBuffered := output.(*bufio.Writer)
	if !isBuffered {
		// Otherwise create a new buffered writer and flush after writing.
		if p.csvOutput == nil {
			p.csvOutput = bufio.NewWriterSize(output, 4096)
		} else {
			p.csvOutput.Reset(output)
		}
		output = p.csvOutput
		flush = p.csvOutput.Flush
	}

	// Given the above, creating a new one of these is cheap.
	writer := csv.NewWriter(output)
	writer.Comma = p.csvOutputConfig.Separator
	writer.UseCRLF = p.newlineOutputCRLF
	err := writer.Write(fields)
	if err != nil {
		return err
	}
	if flush != nil {
		return flush()
	}
	return nil
}

// Determine the output stream for given redirect token and
// destination (file or pipe name)
func (p *interp) getOutputStream(redirect lexer.Token, destValue value) (io.Writer, error) {
	name := p.toString(destValue)
	if _, ok := p.inputStreams[name]; ok {
		return nil, newError("can't write to reader stream")
	}
	if w, ok := p.outputStreams[name]; ok {
		return w, nil
	}

	switch redirect {
	case lexer.GREATER, lexer.APPEND:
		// Write or append to file
		if name == "-" {
			// filename of "-" means write to stdout, eg: print "x" >"-"
			return p.output, nil
		}
		if p.noFileWrites {
			return nil, newError("can't write to file due to NoFileWrites")
		}

		p.flushOutputAndError() // ensure synchronization

		// No need to open /dev/stdout or /dev/stderr, just use existing streams.
		// This also makes writing to these stream names portable on Windows.
		switch name {
		case "/dev/stderr":
			return p.errorOutput, nil
		case "/dev/stdout":
			return p.output, nil
		}

		wfs, ok := p.fileSystem.(WriteFS)
		if !ok {
			return nil, newError("can't write to file %q: filesystem is read-only", name)
		}
		var f io.WriteCloser
		var err error
		if redirect == lexer.GREATER {
			f, err = wfs.Create(name)
		} else {
			f, err = wfs.Append(name)
		}
		if err != nil {
			return nil, newError("output redirection error: %s", err)
		}
		out := newOutFileStream(f, outputBufSize)
		p.outputStreams[name] = out
		return out, nil

	case lexer.PIPE:
		// Pipe to command
		if p.noExec {
			return nil, newError("can't write to pipe due to NoExec")
		}
		p.flushOutputAndError() // ensure synchronization
		p.syncOutputs()
		run, ctx, stdout, stderr := p.exec, p.ctx, p.output, p.errorOutput
		out := newOutCmdStream(func(stdin io.Reader) (int, error) {
			return run(ctx, name, stdin, stdout, stderr)
		})
		p.outputStreams[name] = out
		return out, nil

	default:
		// Should never happen
		panic(fmt.Sprintf("unexpected redirect type %s", redirect))
	}
}

// Makes stdout and stderr safe for concurrent use, before starting a command
// that runs in its own goroutine and may write to them while the program
// also does. This is done only when needed, as locking on every write slows
// down print.
func (p *interp) syncOutputs() {
	p.output, p.errorOutput = syncWriters(p.output, p.errorOutput)
}

// Reports whether the execution context has been cancelled. If so, an error
// from a command is most likely due to the cancellation, so isn't printed.
func (p *interp) ctxCanceled() bool {
	return p.checkCtx && p.ctx.Err() != nil
}

// shellExec returns the default Config.Exec function, which runs the command
// line using shellCommand and os/exec.
//
// The exit status returned mimics gawk:
//
//  1. Returns the exit status of the child process and nil error on normal exit.
//  2. Returns 256 + signal on unhandled signal exit.
//  3. Returns 512 + signal on unhandled signal exit which caused a core dump.
//
// Any other error (such as failure to start the command) returns -1 and err.
func shellExec(shellCommand []string) ExecFunc {
	return func(ctx context.Context, cmdline string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		args := append(shellCommand[1:len(shellCommand):len(shellCommand)], cmdline)
		cmd := exec.CommandContext(ctx, shellCommand[0], args...)
		cmd.Stdin = stdin
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		// Ensure stdout/stderr pipes being held open don't keep process running.
		cmd.WaitDelay = 250 * time.Millisecond
		err := cmd.Run()
		if err != nil {
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				// Start error or I/O error copying stdin/stdout/stderr.
				return -1, err
			}
			status, ok := ee.ProcessState.Sys().(syscall.WaitStatus)
			if !ok {
				// Maybe not all platforms support WaitStatus?
				return -1, err
			}
			switch {
			case status.CoreDump():
				return 512 + int(status.Signal()), nil
			case status.Signaled():
				return 256 + int(status.Signal()), nil
			case status.Exited():
				return status.ExitStatus(), nil
			default:
				return -1, err
			}
		}
		return 0, nil
	}
}

// Get input Scanner to use for "getline" based on file name
func (p *interp) getInputScannerFile(name string) (*bufio.Scanner, error) {
	if _, ok := p.outputStreams[name]; ok {
		return nil, newError("can't read from writer stream")
	}
	if _, ok := p.inputStreams[name]; ok {
		return p.scanners[name], nil
	}
	if name == "-" {
		// filename of "-" means read from stdin, eg: getline <"-"
		if scanner, ok := p.scanners["-"]; ok {
			return scanner, nil
		}
		scanner := p.newScanner(p.stdin, make([]byte, inputBufSize))
		p.scanners[name] = scanner
		return scanner, nil
	}
	if p.noFileReads {
		return nil, newError("can't read from file due to NoFileReads")
	}
	f, err := p.fileSystem.Open(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCantOpen, err) // caller returns -1
	}
	in := newInFileStream(f)
	scanner := p.newScanner(in, make([]byte, inputBufSize))
	p.scanners[name] = scanner
	p.inputStreams[name] = in
	return scanner, nil
}

// Get input Scanner to use for "getline" based on pipe name
func (p *interp) getInputScannerPipe(name string) (*bufio.Scanner, error) {
	if _, ok := p.outputStreams[name]; ok {
		return nil, newError("can't read from writer stream")
	}
	if _, ok := p.inputStreams[name]; ok {
		return p.scanners[name], nil
	}
	if p.noExec {
		return nil, newError("can't read from pipe due to NoExec")
	}
	p.flushOutputAndError() // ensure synchronization
	p.syncOutputs()
	run, ctx, stdin, stderr := p.exec, p.ctx, p.stdin, p.errorOutput
	in := newInCmdStream(func(stdout io.Writer) (int, error) {
		return run(ctx, name, stdin, stdout, stderr)
	})
	scanner := p.newScanner(in, make([]byte, inputBufSize))
	p.inputStreams[name] = in
	p.scanners[name] = scanner
	return scanner, nil
}

// Create a new buffered Scanner for reading input records
func (p *interp) newScanner(input io.Reader, buffer []byte) *bufio.Scanner {
	scanner := bufio.NewScanner(input)
	switch {
	case p.inputMode == CSVMode || p.inputMode == TSVMode:
		splitter := csvSplitter{
			separator:     p.csvInputConfig.Separator,
			sepLen:        utf8.RuneLen(p.csvInputConfig.Separator),
			comment:       p.csvInputConfig.Comment,
			header:        p.csvInputConfig.Header,
			fields:        &p.fields,
			setFieldNames: p.setFieldNames,
		}
		scanner.Split(splitter.scan)
	default:
		splitter := recordSplitter{
			rs:        &p.recordSep,
			blankLine: blankLineSplitter{terminator: &p.recordTerminator},
			regex:     regexSplitter{re: &p.recordSepRegex, terminator: &p.recordTerminator},
		}
		scanner.Split(splitter.scan)
	}
	scanner.Buffer(buffer, maxRecordLength)
	return scanner
}

// setFieldNames is called by csvSplitter.scan on the first row (if the
// "header" option is specified).
func (p *interp) setFieldNames(names []string) {
	p.fieldNames = names
	p.fieldIndexes = nil // clear name-to-index cache

	// Populate FIELDS array (mapping of field indexes to field names).
	fieldsArray := p.array(resolver.Global, p.arrayIndexes["FIELDS"])
	for k := range fieldsArray {
		delete(fieldsArray, k)
	}
	for i, name := range names {
		fieldsArray[strconv.Itoa(i+1)] = str(name)
	}
}

// Copied from bufio/scan.go in the stdlib: I guess it's a bit more
// efficient than bytes.TrimSuffix(data, []byte("\r"))
func dropCR(data []byte) []byte {
	if len(data) > 0 && data[len(data)-1] == '\r' {
		return data[:len(data)-1]
	}
	return data
}

func dropLF(data []byte) []byte {
	if len(data) > 0 && data[len(data)-1] == '\n' {
		return data[:len(data)-1]
	}
	return data
}

// Splitter that splits records according to the current value of RS. It
// chooses the splitter on every call, rather than once when the Scanner is
// created, so that a change to RS takes effect from the next record, even
// partway through an input stream. The Scanner's buffered input is kept.
type recordSplitter struct {
	rs        *string // pointer to p.recordSep
	blankLine blankLineSplitter
	regex     regexSplitter
}

func (s recordSplitter) scan(data []byte, atEOF bool) (advance int, token []byte, err error) {
	rs := *s.rs
	switch {
	case rs == "\n":
		// Handles Windows line endings by dropping a CR before the LF
		return bufio.ScanLines(data, atEOF)
	case rs == "":
		// Empty string for RS means split on \n\n (blank lines)
		return s.blankLine.scan(data, atEOF)
	case len(rs) == 1:
		return byteSplitter{sep: rs[0]}.scan(data, atEOF)
	default:
		// Multi-byte and single char but multi-byte RS use regex
		return s.regex.scan(data, atEOF)
	}
}

type blankLineSplitter struct {
	terminator *string
}

func (s blankLineSplitter) scan(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}

	// Skip newlines at beginning of data
	i := 0
	for i < len(data) && (data[i] == '\n' || data[i] == '\r') {
		i++
	}
	if i >= len(data) {
		// At end of data after newlines, skip entire data block
		return i, nil, nil
	}
	start := i

	// Try to find two consecutive newlines (or \n\r\n for Windows)
	for ; i < len(data); i++ {
		if data[i] != '\n' {
			continue
		}
		end := i
		if i+1 < len(data) && data[i+1] == '\n' {
			i += 2
			for i < len(data) && (data[i] == '\n' || data[i] == '\r') {
				i++ // Skip newlines at end of record
			}
			*s.terminator = string(data[end:i])
			return i, dropCR(data[start:end]), nil
		}
		if i+2 < len(data) && data[i+1] == '\r' && data[i+2] == '\n' {
			i += 3
			for i < len(data) && (data[i] == '\n' || data[i] == '\r') {
				i++ // Skip newlines at end of record
			}
			*s.terminator = string(data[end:i])
			return i, dropCR(data[start:end]), nil
		}
	}

	// If we're at EOF, we have one final record; return it
	if atEOF {
		token = dropCR(dropLF(data[start:]))
		*s.terminator = string(data[len(token):])
		return len(data), token, nil
	}

	// Request more data
	return 0, nil, nil
}

// Splitter that splits records on the given separator byte
type byteSplitter struct {
	sep byte
}

func (s byteSplitter) scan(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexByte(data, s.sep); i >= 0 {
		// We have a full sep-terminated record
		return i + 1, data[:i], nil
	}
	// If at EOF, we have a final, non-terminated record; return it
	if atEOF {
		return len(data), data, nil
	}
	// Request more data
	return 0, nil, nil
}

// Splitter that splits records on the given regular expression.
type regexSplitter struct {
	// Use a pointer to a *Regexp (&p.recordSepRegex) so that the splitter always reads
	// the current regex, allowing dynamic changes to RS during execution.
	re         **regexp.Regexp
	terminator *string
}

// regexFlagsLen is the number of bytes compiler.AddRegexFlags adds to a regex.
var regexFlagsLen = len(compiler.AddRegexFlags(""))

func (s regexSplitter) scan(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	loc := (*s.re).FindIndex(data)
	// Note: for a regex such as "()", loc[0]==loc[1]. Gawk behavior for this
	// case is to match the entire input.
	if loc != nil && loc[0] != loc[1] {
		// More data could give a longer match (RS="\n+") or one that starts
		// earlier (RS="b|abcd" with "abc" read so far). Like gawk, unless RS
		// is a plain string, request more data if the match ends within
		// len(RS) bytes of the end of the data read so far.
		rsLen := len((*s.re).String()) - regexFlagsLen
		if !atEOF && len(data)-loc[1] < rsLen {
			if _, complete := (*s.re).LiteralPrefix(); !complete {
				return 0, nil, nil
			}
		}
		*s.terminator = string(data[loc[0]:loc[1]]) // set RT special variable
		return loc[1], data[:loc[0]], nil
	}
	// If at EOF, we have a final, non-terminated record; return it
	if atEOF {
		*s.terminator = ""
		return len(data), data, nil
	}
	// Request more data
	return 0, nil, nil
}

// Splitter that splits records in CSV or TSV format.
type csvSplitter struct {
	separator rune
	sepLen    int
	comment   rune
	header    bool

	recordBuffer []byte
	fieldIndexes []int
	doneBOMCheck bool

	fields        *[]string
	setFieldNames func(names []string)
	rowNum        int
}

// Parse s as a single CSV/TSV record, storing its fields in *fields, and
// report whether a record was parsed.
func (p *interp) parseCSVRecord(s string, fields *[]string) bool {
	splitter := csvSplitter{
		separator: p.csvInputConfig.Separator,
		sepLen:    utf8.RuneLen(p.csvInputConfig.Separator),
		comment:   p.csvInputConfig.Comment,
		fields:    fields,
	}
	scanner := bufio.NewScanner(strings.NewReader(s))
	scanner.Split(splitter.scan)
	if p.splitBuffer == nil {
		p.splitBuffer = make([]byte, inputBufSize)
	}
	scanner.Buffer(p.splitBuffer, maxRecordLength)
	return scanner.Scan()
}

// The structure of this code is taken from the stdlib encoding/csv Reader
// code, which is licensed under a compatible BSD-style license.
//
// We don't support all encoding/csv features: FieldsPerRecord is not
// supported, LazyQuotes is always on, and TrimLeadingSpace is always off.
func (s *csvSplitter) scan(data []byte, atEOF bool) (advance int, token []byte, err error) {
	// scanRecord can consume input without returning a token (the BOM or the
	// header row). Keep scanning in the same call, because once the reader
	// has hit EOF, bufio.Scanner stops after any call that returns no token.
	for {
		n, tok, err := s.scanRecord(data[advance:], atEOF)
		advance += n
		if n == 0 || tok != nil || err != nil {
			return advance, tok, err
		}
	}
}

// scanRecord scans a single CSV record, or skips a leading BOM or the header
// row (returning a nil token in that case).
func (s *csvSplitter) scanRecord(data []byte, atEOF bool) (advance int, token []byte, err error) {
	// Some CSV files are saved with a UTF-8 BOM at the start; skip it.
	if !s.doneBOMCheck {
		if !atEOF && (len(data) == 1 && data[0] == 0xEF || len(data) == 2 && data[0] == 0xEF && data[1] == 0xBB) {
			return 0, nil, nil // not enough bytes for BOM, request more data
		}
		s.doneBOMCheck = true
		if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
			return 3, nil, nil // skip BOM, Scanner will call us again
		}
	}

	origData := data
	if atEOF && len(data) == 0 {
		// No more data, tell Scanner to stop.
		return 0, nil, nil
	}

	readLine := func() []byte {
		newline := bytes.IndexByte(data, '\n')
		var line []byte
		switch {
		case newline >= 0:
			// Process a single line (including newline).
			line = data[:newline+1]
			data = data[newline+1:]
		case atEOF:
			// If at EOF, we have a final record without a newline.
			line = data
			data = data[len(data):]
		default:
			// Need more data
			return nil
		}

		// For backwards compatibility, drop trailing \r before EOF.
		if len(line) > 0 && atEOF && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
			advance++
		}

		return line
	}

	// Read line (automatically skipping past empty lines and any comments).
	skip := 0
	var line []byte
	for {
		line = readLine()
		if len(line) == 0 {
			return 0, nil, nil // Request more data
		}
		if s.comment != 0 && nextRune(line) == s.comment {
			advance += len(line)
			skip += len(line)
			continue // Skip comment lines
		}
		if len(line) == lenNewline(line) {
			advance += len(line)
			skip += len(line)
			continue // Skip empty lines
		}
		break
	}

	// Parse each field in the record.
	const quoteLen = len(`"`)
	tokenHasCR := false
	s.recordBuffer = s.recordBuffer[:0]
	s.fieldIndexes = s.fieldIndexes[:0]
parseField:
	for {
		if len(line) == 0 || line[0] != '"' {
			// Non-quoted string field
			i := bytes.IndexRune(line, s.separator)
			field := line
			if i >= 0 {
				advance += i + s.sepLen
				field = field[:i]
			} else {
				advance += len(field)
				field = field[:len(field)-lenNewline(field)]
			}
			s.recordBuffer = append(s.recordBuffer, field...)
			s.fieldIndexes = append(s.fieldIndexes, len(s.recordBuffer))
			if i >= 0 {
				line = line[i+s.sepLen:]
				continue parseField
			}
			break parseField
		} else {
			// Quoted string field
			line = line[quoteLen:]
			advance += quoteLen
			for {
				i := bytes.IndexByte(line, '"')
				if i >= 0 {
					// Hit next quote.
					s.recordBuffer = append(s.recordBuffer, line[:i]...)
					line = line[i+quoteLen:]
					advance += i + quoteLen
					switch rn := nextRune(line); {
					case rn == '"':
						// `""` sequence (append quote).
						s.recordBuffer = append(s.recordBuffer, '"')
						line = line[quoteLen:]
						advance += quoteLen
					case rn == s.separator:
						// `",` sequence (end of field).
						line = line[s.sepLen:]
						s.fieldIndexes = append(s.fieldIndexes, len(s.recordBuffer))
						advance += s.sepLen
						continue parseField
					case lenNewline(line) == len(line):
						// `"\n` sequence (end of line).
						s.fieldIndexes = append(s.fieldIndexes, len(s.recordBuffer))
						advance += len(line)
						break parseField
					default:
						// `"` sequence (bare quote).
						s.recordBuffer = append(s.recordBuffer, '"')
					}
				} else if len(line) > 0 {
					// Hit end of line (copy all data so far).
					advance += len(line)
					newlineLen := lenNewline(line)
					if newlineLen == 2 {
						tokenHasCR = true
						s.recordBuffer = append(s.recordBuffer, line[:len(line)-2]...)
						s.recordBuffer = append(s.recordBuffer, '\n')
					} else {
						s.recordBuffer = append(s.recordBuffer, line...)
					}
					line = readLine()
					if line == nil {
						return 0, nil, nil // Request more data
					}
				} else {
					// Abrupt end of file.
					s.fieldIndexes = append(s.fieldIndexes, len(s.recordBuffer))
					advance += len(line)
					break parseField
				}
			}
		}
	}

	// Create a single string and create slices out of it.
	// This pins the memory of the fields together, but allocates once.
	strBuf := string(s.recordBuffer) // Convert to string once to batch allocations
	fields := make([]string, len(s.fieldIndexes))
	preIdx := 0
	for i, idx := range s.fieldIndexes {
		fields[i] = strBuf[preIdx:idx]
		preIdx = idx
	}

	if s.rowNum == 0 && s.header {
		// Set header field names and advance, but don't return a line (token).
		s.rowNum++
		s.setFieldNames(fields)
		return advance, nil, nil
	}

	// Normal row, set fields and return a line (token).
	s.rowNum++
	*s.fields = fields
	token = origData[skip:advance]
	token = token[:len(token)-lenNewline(token)]
	if tokenHasCR {
		token = bytes.ReplaceAll(token, []byte{'\r'}, nil)
	}
	return advance, token, nil
}

// lenNewline reports the number of bytes for the trailing \n.
func lenNewline(b []byte) int {
	if len(b) > 0 && b[len(b)-1] == '\n' {
		if len(b) > 1 && b[len(b)-2] == '\r' {
			return 2
		}
		return 1
	}
	return 0
}

// nextRune returns the next rune in b or utf8.RuneError.
func nextRune(b []byte) rune {
	r, _ := utf8.DecodeRune(b)
	return r
}

// Setup for a new input file with given name (empty string if stdin)
func (p *interp) setFile(filename string) {
	p.filename = numStr(filename)
	p.fileLineNum = num(0)
	p.hadFiles = true
}

// Setup for a new input line (but don't parse it into fields till we
// need to)
func (p *interp) setLine(line string, isTrueStr bool) {
	p.line = line
	p.lineIsTrueStr = isTrueStr
	p.haveFields = false
	p.reparseCSV = true

	// POSIX says that fields should be evaluated as if they were split using
	// the value of FS at the time that record's value was read. Because we
	// split fields lazily, we need to save FS here.
	p.savedFieldSep = p.fieldSep
	p.savedFieldSepRegex = p.fieldSepRegex
}

// Splits on a regex, appending each field to fields and returning the
// new slice (for efficiency).
func splitOnRegex(fields []string, line string, re *regexp.Regexp) []string {
	indices := re.FindAllStringIndex(line, -1)
	prevIndex := 0
	for _, match := range indices {
		start, end := match[0], match[1]
		// skip empty matches (https://www.austingroupbugs.net/view.php?id=1468)
		if start == end {
			continue
		}
		fields = append(fields, line[prevIndex:start])
		prevIndex = end
	}
	fields = append(fields, line[prevIndex:])
	return fields
}

// Splits on a single byte, appending each field to fields and returning
// the new slice (for efficiency).
func splitOnByte(fields []string, line string, sep byte) []string {
	for {
		i := strings.IndexByte(line, sep)
		if i < 0 {
			return append(fields, line)
		}
		fields = append(fields, line[:i])
		line = line[i+1:]
	}
}

// Ensure that the current line is parsed into fields, splitting it
// into fields if it hasn't been already
func (p *interp) ensureFields() {
	if p.haveFields {
		return
	}
	p.haveFields = true

	switch {
	case p.inputMode == CSVMode || p.inputMode == TSVMode:
		// Normally fields have already been parsed by csvSplitter
		if p.reparseCSV && !p.parseCSVRecord(p.line, &p.fields) {
			p.fields = nil
		}
	case p.savedFieldSep == " ":
		// FS space (default) means split fields on any whitespace
		p.fields = strings.Fields(p.line)
	case p.line == "":
		p.fields = nil
	case len(p.savedFieldSep) == 1:
		p.fields = splitOnByte(p.fields[:0], p.line, p.savedFieldSep[0])
	case utf8.RuneCountInString(p.savedFieldSep) <= 1:
		// 1-char FS is handled as plain split (not regex)
		p.fields = strings.Split(p.line, p.savedFieldSep)
	default:
		// Split on FS as a regex
		p.fields = splitOnRegex(p.fields[:0], p.line, p.savedFieldSepRegex)
	}

	// Special case for when RS=="" and FS is single character,
	// split on newline in addition to FS. See more here:
	// https://www.gnu.org/software/gawk/manual/html_node/Multiple-Line.html
	if p.inputMode == DefaultMode && p.recordSep == "" && utf8.RuneCountInString(p.savedFieldSep) == 1 {
		fields := make([]string, 0, len(p.fields))
		for _, field := range p.fields {
			lines := strings.Split(field, "\n")
			for _, line := range lines {
				trimmed := strings.TrimSuffix(line, "\r")
				fields = append(fields, trimmed)
			}
		}
		p.fields = fields
	}

	p.fieldsIsTrueStr = p.fieldsIsTrueStr[:0] // avoid allocation most of the time
	for range p.fields {
		p.fieldsIsTrueStr = append(p.fieldsIsTrueStr, false)
	}
	p.numFields = num(float64(len(p.fields)))
}

// Fetch next line (record) of input from current input file, opening
// next input file if done with previous one
func (p *interp) nextLine() (string, error) {
	for {
		if p.scanner == nil {
			if prevInput, ok := p.input.(io.Closer); ok && p.input != p.stdin {
				// Previous input is file, close it
				_ = prevInput.Close()
			}
			err := p.openNextInput()
			if err != nil {
				return "", err
			}
			if p.inputBuffer == nil { // reuse buffer from last input file
				p.inputBuffer = make([]byte, inputBufSize)
			}
			p.scanner = p.newScanner(p.input, p.inputBuffer)
		}
		p.recordTerminator = p.recordSep // will be overridden if RS is "" or multiple chars
		if p.scanner.Scan() {
			// We scanned some input, break and return it
			break
		}
		err := p.scanner.Err()
		if err != nil {
			return "", fmt.Errorf("error reading from input: %s", err)
		}
		// Signal loop to move onto next file
		p.scanner = nil
	}

	// Got a line (record) of input, return it
	p.lineNum = num(p.lineNum.num() + 1)
	p.fileLineNum = num(p.fileLineNum.num() + 1)
	return p.scanner.Text(), nil
}

// Set p.input to the next input file named in ARGV, handling any var=value
// assignments along the way. If ARGV doesn't name any files, use stdin.
// Return io.EOF when there's no more input.
func (p *interp) openNextInput() error {
	for p.filenameIndex < int(p.argc.num()) {
		// Fetch next filename from ARGV. Index the map directly, as
		// arrayGet would create the element if not present.
		argvArray := p.array(resolver.Global, p.arrayIndexes["ARGV"])
		filename := p.toString(argvArray[strconv.Itoa(p.filenameIndex)])
		p.filenameIndex++

		// Is it actually a var=value assignment?
		var matches []string
		if !p.noArgVars {
			matches = varEqualsValueRegex.FindStringSubmatch(filename)
		}
		if len(matches) >= 3 {
			// Yep, set variable to value and keep going
			name, val := matches[1], matches[2]
			// Oddly, var=value args must interpret escapes (issue #129)
			unescaped, err := lexer.Unescape(val)
			if err == nil {
				val = unescaped
			}
			err = p.setVarByName(name, val)
			if err != nil {
				return err
			}
			continue
		}

		switch filename {
		case "":
			// ARGV arg is empty string, skip
			p.input = nil
			continue
		case "-":
			// ARGV arg is "-" meaning stdin
			p.input = p.stdin
		default:
			// A regular file name, open it
			if p.noFileReads {
				return newError("can't read from file due to NoFileReads")
			}
			input, err := p.fileSystem.Open(filename)
			if err != nil {
				return err
			}
			p.input = input
		}
		p.setFile(filename)
		return nil
	}

	if p.hadFiles {
		// Done with ARGV args, all done with input
		return io.EOF
	}
	// Moved past number of ARGV args and haven't seen any files, use stdin
	p.input = p.stdin
	p.setFile("-")
	return nil
}

// Write output string to given writer, producing correct line endings
// on Windows (CR LF).
func writeOutput(w io.Writer, s string, crlfNewline bool) error {
	if crlfNewline {
		// First normalize to \n, then convert all newlines to \r\n
		// (on Windows). NOTE: creating two new strings is almost
		// certainly slow; would be better to create a custom Writer.
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\n", "\r\n")
	}
	_, err := io.WriteString(w, s)
	return err
}

// Close all streams and so on (after program execution). Errors closing
// streams are printed, like close() does, unless quiet is true.
func (p *interp) closeAll(quiet bool) {
	if prevInput, ok := p.input.(io.Closer); ok {
		_ = prevInput.Close()
	}
	for name, r := range p.inputStreams {
		// Check ctxCanceled after Close, as the command may only finish then.
		if err := r.Close(); err != nil && !quiet && !p.ctxCanceled() {
			p.printErrorf("error closing %q: %v\n", name, err)
		}
	}
	for name, w := range p.outputStreams {
		if err := w.Close(); err != nil && !quiet && !p.ctxCanceled() {
			p.printErrorf("error closing %q: %v\n", name, err)
		}
	}
	if f, ok := p.output.(flusher); ok {
		_ = f.Flush()
	}
	if f, ok := p.errorOutput.(flusher); ok {
		_ = f.Flush()
	}
}

// Flush all output streams as well as standard output. Report whether all
// streams were flushed successfully (logging error(s) if not).
func (p *interp) flushAll() bool {
	allGood := true
	for name, writer := range p.outputStreams {
		if !p.flushWriter(name, writer) {
			allGood = false
		}
	}
	if !p.flushWriter("stdout", p.output) {
		allGood = false
	}
	return allGood
}

// Flush a single, named output stream, and report whether it was flushed
// successfully (logging an error if not).
func (p *interp) flushStream(name string) bool {
	writer := p.outputStreams[name]
	if writer == nil {
		p.printErrorf("error flushing %q: not an output file or pipe\n", name)
		return false
	}
	return p.flushWriter(name, writer)
}

type flusher interface {
	Flush() error
}

// Flush given output writer, and report whether it was flushed successfully
// (logging an error if not).
func (p *interp) flushWriter(name string, writer io.Writer) bool {
	flusher, ok := writer.(flusher)
	if !ok {
		return true // not a flusher, don't error
	}
	err := flusher.Flush()
	if err != nil {
		p.printErrorf("error flushing %q: %v\n", name, err)
		return false
	}
	return true
}

// Flush output and error streams.
func (p *interp) flushOutputAndError() {
	if flusher, ok := p.output.(flusher); ok {
		_ = flusher.Flush()
	}
	if flusher, ok := p.errorOutput.(flusher); ok {
		_ = flusher.Flush()
	}
}

// Print a message to the error output stream, flushing as necessary.
func (p *interp) printErrorf(format string, args ...any) {
	if flusher, ok := p.output.(flusher); ok {
		_ = flusher.Flush() // ensure synchronization
	}
	fmt.Fprintf(p.errorOutput, format, args...)
	if flusher, ok := p.errorOutput.(flusher); ok {
		_ = flusher.Flush()
	}
}
