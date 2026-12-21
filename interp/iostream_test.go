package interp

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

const (
	outputStreamBufferSize = 1024
)

func TestStreamDoubleClose(t *testing.T) {
	dir := t.TempDir()
	t.Run("InFile", func(t *testing.T) {
		f, err := os.Create(filepath.Join(dir, "infile"))
		if err != nil {
			t.Fatal(err)
		}
		in := newInFileStream(f)
		checkDoubleClose(t, in)
	})
	t.Run("OutFile", func(t *testing.T) {
		f, err := os.Create(filepath.Join(dir, "outfile"))
		if err != nil {
			t.Fatal(err)
		}
		out := newOutFileStream(f, outputStreamBufferSize)
		checkDoubleClose(t, out)
	})
	t.Run("InCmd", func(t *testing.T) {
		defaultExec := shellExec(defaultShellCommand)
		in := newInCmdStream(func(stdout io.Writer) (int, error) {
			return defaultExec(context.Background(), "echo close me", nil, stdout, nil)
		})
		checkDoubleClose(t, in)
	})
	t.Run("OutCmd", func(t *testing.T) {
		defaultExec := shellExec(defaultShellCommand)
		out := newOutCmdStream(func(stdin io.Reader) (int, error) {
			return defaultExec(context.Background(), "echo close me", stdin, io.Discard, nil)
		})
		checkDoubleClose(t, out)
	})
}

type streamCloser interface {
	ExitCode() int
	Close() error
}

func checkDoubleClose(t *testing.T, sc streamCloser) {
	t.Helper()
	if err := sc.Close(); err != nil {
		t.Fatal(err)
	}
	exitCode := sc.ExitCode()
	if err := sc.Close(); !errors.Is(err, errDoubleClose) {
		t.Error("expected stream.Close() to return error on double close")
	}
	if sc.ExitCode() != exitCode {
		t.Error("expected stream.ExitCode() to stay the same")
	}
}
