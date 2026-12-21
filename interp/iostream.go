package interp

// I/O streams are interfaces which allow file redirects and command pipelines to be treated
// equivalently.

import (
	"bufio"
	"errors"
	"io"
	"os"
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
