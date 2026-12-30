package linux_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/linux"
)

// stubEditor runs edit against source as input and captures the result. If
// editErr is set, EditFile returns it after (or instead of) running edit.
type stubEditor struct {
	source  string
	result  bytes.Buffer
	editErr error
}

func (s *stubEditor) EditFile(_ context.Context, _ string, edit func(io.Reader, io.Writer) error) error {
	err := edit(strings.NewReader(s.source), &s.result)
	if err != nil {
		return err
	}

	return s.editErr
}

var errBoom = errors.New("boom")

// errEditor exercises the "EditFile returned an error" passthrough.
type errEditor struct{}

func (errEditor) EditFile(context.Context, string, func(io.Reader, io.Writer) error) error {
	return errBoom
}

// srcErrEditor exercises the scanner-read-error branch by feeding the edit
// closure a reader that always fails.
type srcErrEditor struct{}

func (srcErrEditor) EditFile(_ context.Context, _ string, edit func(io.Reader, io.Writer) error) error {
	return edit(iotest.ErrReader(errBoom), io.Discard)
}

// dstErrEditor exercises the writer-error branch by feeding a writer that always fails.
type dstErrEditor struct{ source string }

func (d dstErrEditor) EditFile(_ context.Context, _ string, edit func(io.Reader, io.Writer) error) error {
	return edit(strings.NewReader(d.source), failingWriter{})
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errBoom }

func TestInsertPasswdEntry_InsertsBeforeLargerID(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\nbin:x:2:\nusers:x:100:\nnogroup:x:65534:\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3)
	require.NoError(t, err)
	require.Equal(t, "root:x:0:\nbin:x:2:\nusers:x:100:\ndev:x:1000:\nnogroup:x:65534:\n", e.result.String())
}

func TestInsertPasswdEntry_AppendsWhenAllSmaller(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\nbin:x:2:\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3)
	require.NoError(t, err)
	require.Equal(t, "root:x:0:\nbin:x:2:\ndev:x:1000:\n", e.result.String())
}

func TestInsertPasswdEntry_PrependsWhenAllLarger(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "nobody:x:65534:\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3)
	require.NoError(t, err)
	require.Equal(t, "dev:x:1000:\nnobody:x:65534:\n", e.result.String())
}

func TestInsertPasswdEntry_EmptyInput(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: ""}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3)
	require.NoError(t, err)
	require.Equal(t, "dev:x:1000:\n", e.result.String())
}

func TestInsertPasswdEntry_PasswdFormat(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "" +
		"root:*:0:0:root:/root:/bin/bash\n" +
		"daemon:*:1:1:daemon:/usr/sbin:/usr/sbin/nologin\n" +
		"nobody:*:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/passwd",
		"dev:x:1000:1000::/home/dev:/bin/bash", 3)
	require.NoError(t, err)
	require.Equal(t,
		"root:*:0:0:root:/root:/bin/bash\n"+
			"daemon:*:1:1:daemon:/usr/sbin:/usr/sbin/nologin\n"+
			"dev:x:1000:1000::/home/dev:/bin/bash\n"+
			"nobody:*:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n",
		e.result.String())
}

func TestInsertPasswdEntry_CustomIDColumn(t *testing.T) {
	t.Parallel()
	// subuid-style: name:start:count — key by column 2.
	e := &stubEditor{source: "root:100000:65536\nsystemd:200000:65536\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/subuid", "dev:150000:65536", 2)
	require.NoError(t, err)
	require.Equal(t, "root:100000:65536\ndev:150000:65536\nsystemd:200000:65536\n", e.result.String())
}

func TestInsertPasswdEntry_EntryTooFewFields(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev", 3)
	require.ErrorContains(t, err, "invalid entry")
	require.Empty(t, e.result.String())
}

func TestInsertPasswdEntry_EntryNonNumericID(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:notanumber:", 3)
	require.ErrorContains(t, err, "invalid ID")
	require.Empty(t, e.result.String())
}

func TestInsertPasswdEntry_LineTooFewFields(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\ntruncated\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3)
	require.ErrorContains(t, err, "invalid line")
}

func TestInsertPasswdEntry_LineNonNumericID(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\nweird:x:notanumber:\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3)
	require.ErrorContains(t, err, "invalid ID")
}

func TestInsertPasswdEntry_IDAlreadyPresent(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\nother:x:1000:\nnobody:x:65534:\n"}
	err := linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3)
	require.ErrorContains(t, err, "id already present")
}

func TestInsertPasswdEntry_ScannerReadError(t *testing.T) {
	t.Parallel()
	err := linux.InsertPasswdEntry(t.Context(), srcErrEditor{}, "/etc/group", "dev:x:1000:", 3)
	require.ErrorContains(t, err, "cannot read")
	require.ErrorIs(t, err, errBoom)
}

func TestInsertPasswdEntry_WriteError(t *testing.T) {
	t.Parallel()
	for name, source := range map[string]string{
		"no lines":          "",
		"entry at the end":  "root:x:0:\n",
		"entry at the top":  "nobody:x:65534:\n",
		"entry in between":  "root:x:0:\nnobody:x:65534:\n",
		"no newline at end": "root:x:0:",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := linux.InsertPasswdEntry(t.Context(), dstErrEditor{source: source}, "/etc/group", "dev:x:1000:", 3)
			require.EqualError(t, err, "cannot write: boom")
			require.ErrorIs(t, err, errBoom)
		})
	}
}

// leavingEditor plays a target that takes a number of lines and then stops reading.
type leavingEditor struct {
	source   string
	numLines int

	lines []string
}

func (e *leavingEditor) EditFile(_ context.Context, _ string, edit func(io.Reader, io.Writer) error) error {
	return edit(strings.NewReader(e.source), e)
}

func (e *leavingEditor) Write(data []byte) (int, error) {
	if len(e.lines) == e.numLines {
		return 0, &fs.PathError{Op: "write", Path: "|1", Err: syscall.EPIPE}
	}
	e.lines = append(e.lines, string(data))

	return len(data), nil
}

// All lines are checked before the first write, so whether the edit is correct doesn't depend on somebody reading it.
func TestInsertPasswdEntry_TargetStopsReading(t *testing.T) {
	t.Parallel()
	for numLines := range 5 {
		for _, source := range []string{"", "root:x:0:\n", "nobody:x:65534:\n", "root:x:0:\nnobody:x:65534:\n"} {
			e := &leavingEditor{source: source, numLines: numLines}
			require.NoError(t, linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3))
			require.Len(t, e.lines, min(numLines, strings.Count(source, "\n")+1))
		}
		for source, text := range map[string]string{
			"root:x:0:\nother:x:1000:\n":                    "id already present",
			"root:x:0:\nnobody:x:65534:\nother:x:1000:\n":   "id already present",
			"root:x:0:\nnobody:x:65534:\ntruncated\n":       "invalid line",
			"root:x:0:\nnobody:x:65534:\nweird:x:number:\n": `invalid ID: strconv.Atoi: parsing "number": invalid syntax`,
		} {
			e := &leavingEditor{source: source, numLines: numLines}
			require.EqualError(t, linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3), text)
			require.Empty(t, e.lines)
		}
	}
}

// An edit that fails must not have written anything, also if the reason stands in the last line.
func TestInsertPasswdEntry_NothingWrittenOnFailure(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\nnobody:x:65534:\nother:x:1000:\n"}
	require.EqualError(t, linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3), "id already present")
	require.Empty(t, e.result.String())
}

func TestInsertPasswdEntry_AddsMissingNewline(t *testing.T) {
	t.Parallel()
	e := &stubEditor{source: "root:x:0:\nbin:x:2:"}
	require.NoError(t, linux.InsertPasswdEntry(t.Context(), e, "/etc/group", "dev:x:1000:", 3))
	require.Equal(t, "root:x:0:\nbin:x:2:\ndev:x:1000:\n", e.result.String())
}

func TestInsertPasswdEntry_EditFileErrorPassthrough(t *testing.T) {
	t.Parallel()
	err := linux.InsertPasswdEntry(t.Context(), errEditor{}, "/etc/group", "dev:x:1000:", 3)
	require.ErrorIs(t, err, errBoom)
}
