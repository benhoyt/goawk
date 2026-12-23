package interp

// I/O streams are interfaces which allow file redirects and command pipelines to be treated
// equivalently.

import (
	"bufio"
	"errors"
	"io"
	"os"
	"reflect"
	"sync"
)

const (
	notClosedExitCode = -127
)

var (
	errDoubleClose = errors.New("close: stream already closed")
)

// firstError returns the first non-nil error or nil if all errors are nil.
func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

type inputStream interface {
	io.ReadCloser
	ExitCode() int
}

type outputStream interface {
	io.WriteCloser
	Flush() error
	ExitCode() int
}

type outFileStream struct {
	*bufio.Writer
	closer   io.Closer
	exitCode int
	closed   bool
}

func newOutFileStream(wc io.WriteCloser, size int) outputStream {
	b := bufio.NewWriterSize(wc, size)
	return &outFileStream{b, wc, notClosedExitCode, false}
}

func (s *outFileStream) Close() error {
	if s.closed {
		return errDoubleClose
	}
	s.closed = true
	flushErr := s.Writer.Flush()
	closeErr := s.closer.Close()
	if err := firstError(flushErr, closeErr); err != nil {
		s.exitCode = -1
		return err
	}
	s.exitCode = 0
	return nil
}

func (s *outFileStream) ExitCode() int {
	return s.exitCode
}

// newPipe returns an OS pipe, so that a child process started by os/exec can
// use its end directly, or an in-memory pipe where OS pipes aren't supported.
func newPipe() (io.ReadCloser, io.WriteCloser) {
	r, w, err := os.Pipe()
	if err != nil {
		return io.Pipe()
	}
	return r, w
}

// A cmdResult is the result of a command run in its own goroutine by a
// command stream: its exit status, or -1 and the error if it could not run.
type cmdResult struct {
	exitCode int
	err      error
}

type outCmdStream struct {
	*bufio.Writer
	closer   io.Closer
	result   chan cmdResult
	exitCode int
	closed   bool
}

func newOutCmdStream(run func(stdin io.Reader) (int, error)) outputStream {
	r, w := newPipe()
	result := make(chan cmdResult, 1)
	go func() {
		exitCode, err := run(r)
		_ = r.Close() // so that the program's writes fail instead of blocking
		if err != nil {
			exitCode = -1
		}
		result <- cmdResult{exitCode, err}
	}()
	return &outCmdStream{bufio.NewWriterSize(w, outputBufSize), w, result, notClosedExitCode, false}
}

func (s *outCmdStream) Close() error {
	if s.closed {
		return errDoubleClose
	}
	s.closed = true
	// The read end of the pipe is only closed once the command returns, so
	// flushing fails only if it returned without reading all of its input.
	// That's not an error (and the error differs by OS, such as EPIPE on Unix
	// and ERROR_NO_DATA on Windows).
	_ = s.Writer.Flush()
	closeErr := s.closer.Close()
	res := <-s.result
	s.exitCode = res.exitCode
	return firstError(res.err, closeErr)
}

func (s *outCmdStream) ExitCode() int {
	return s.exitCode
}

type inFileStream struct {
	io.ReadCloser
	exitCode int
	closed   bool
}

func newInFileStream(rc io.ReadCloser) inputStream {
	return &inFileStream{rc, notClosedExitCode, false}
}

func (s *inFileStream) Close() error {
	if s.closed {
		return errDoubleClose
	}
	s.closed = true
	if err := s.ReadCloser.Close(); err != nil {
		s.exitCode = -1
		return err
	}
	s.exitCode = 0
	return nil
}

func (s *inFileStream) ExitCode() int {
	return s.exitCode
}

type inCmdStream struct {
	io.ReadCloser
	result   chan cmdResult
	exitCode int
	closed   bool
}

func newInCmdStream(run func(stdout io.Writer) (int, error)) inputStream {
	r, w := newPipe()
	result := make(chan cmdResult, 1)
	go func() {
		exitCode, err := run(w)
		_ = w.Close() // so that the program's reads see EOF
		if err != nil {
			exitCode = -1
		}
		result <- cmdResult{exitCode, err}
	}()
	return &inCmdStream{r, result, notClosedExitCode, false}
}

func (s *inCmdStream) Close() error {
	if s.closed {
		return errDoubleClose
	}
	s.closed = true
	// Close our end first, so that a command that's still writing stops
	// instead of blocking.
	closeErr := s.ReadCloser.Close()
	res := <-s.result
	s.exitCode = res.exitCode
	return firstError(res.err, closeErr)
}

func (s *inCmdStream) ExitCode() int {
	return s.exitCode
}

// syncWriters returns versions of output and errorOutput that are safe for
// concurrent use. If they are the same writer, they share one lock. It is
// safe to call again on its results.
func syncWriters(output, errorOutput io.Writer) (io.Writer, io.Writer) {
	syncOutput := newSyncWriter(output)
	if sameWriter(output, errorOutput) {
		return syncOutput, syncOutput
	}
	return syncOutput, newSyncWriter(errorOutput)
}

// sameWriter reports whether a and b are the same pointer (other writers
// may not be comparable).
func sameWriter(a, b io.Writer) bool {
	t := reflect.TypeOf(a)
	return t != nil && t.Kind() == reflect.Pointer && t == reflect.TypeOf(b) && a == b
}

func newSyncWriter(w io.Writer) io.Writer {
	switch w.(type) {
	case *syncWriter:
		return w
	case *os.File:
		// Writes to an *os.File are already safe for concurrent use, and
		// os/exec gives the file itself to a child process, so that it
		// sees the real stdout (a terminal, say) rather than a pipe.
		return w
	default:
		return &syncWriter{w: w}
	}
}

// newSyncReader returns a version of r that is safe for concurrent use. A
// "cmd" | getline command is given stdin and may read it in its own goroutine
// (os/exec copies it to the child's stdin) while the program also reads it.
//
// Unlike the writers, this is done up front, as the input scanners hold on
// to the reader. Reads are buffered by the scanners, so locking is cheap.
func newSyncReader(r io.Reader) io.Reader {
	switch r.(type) {
	case *syncReader:
		return r
	case *os.File:
		// Reads from an *os.File are already safe for concurrent use, and
		// os/exec gives the file itself to a child process.
		return r
	default:
		return &syncReader{r: r}
	}
}

// A syncReader serializes reads from a reader.
type syncReader struct {
	mu sync.Mutex
	r  io.Reader
}

func (s *syncReader) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.r.Read(p)
}

// Close closes the underlying reader if it's an io.Closer, as closeAll
// closes the input when done.
func (s *syncReader) Close() error {
	if c, ok := s.r.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// A syncWriter serializes writes and flushes to a writer.
//
// To write a whole record, print locks mu itself and writes to w directly,
// both so that a command's output can't land in the middle of the record,
// and because locking for each of a record's fields and separators is slow.
//
// It deliberately has no ReadFrom method, even if the underlying writer does
// (as *bufio.Writer does): io.Copy, which os/exec uses to copy a command's
// output, would then hold the lock for the whole life of the command.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (s *syncWriter) WriteString(str string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return io.WriteString(s.w, str)
}

func (s *syncWriter) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.w.(flusher); ok {
		return f.Flush()
	}
	return nil
}
