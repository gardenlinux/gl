package debian_test

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/debian"
)

type errReader struct {
	data    []byte
	pos     int
	failAt  int
	failErr error
}

func (r *errReader) Read(p []byte) (int, error) {
	if r.pos >= r.failAt {
		return 0, r.failErr
	}
	n := copy(p, r.data[r.pos:r.failAt])
	r.pos += n

	return n, nil
}

func newChangelogParser(t *testing.T, r io.Reader) *debian.ChangelogParser {
	t.Helper()
	grammar, err := debian.NewChangelogGrammar()
	require.NoError(t, err)

	return grammar.NewParser(r)
}

func TestParseChangelogTopEntry_Canonical(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		"  * Some change\n" +
		"\n" +
		" -- Aurelien Jarno <aurel32@debian.org>  Thu, 07 May 2026 00:25:31 +0200\n" +
		"\n" +
		"glibc (2.42-15) unstable; urgency=medium\n" +
		"  * older entry\n" +
		" -- Other <o@example.org>  Mon, 01 May 2026 00:00:00 +0000\n"

	entry, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.NoError(t, err)
	require.Equal(t, "glibc", entry.Package)
	require.Equal(t, "2.42-16", entry.Version)
	require.Equal(t, "unstable", entry.Distribution)
	require.Equal(t, "medium", entry.Urgency)
	require.Equal(t, "  * Some change", entry.Body)
	require.Equal(t, "Aurelien Jarno <aurel32@debian.org>", entry.Author)
	require.Equal(t, "Thu, 07 May 2026 00:25:31 +0200", entry.Date)
}

func TestParseChangelogTopEntry_BaseFilesShape(t *testing.T) {
	t.Parallel()

	data := "base-files (13.7) unstable; urgency=low\n" +
		"\n" +
		"  * note\n" +
		"\n" +
		" -- Santiago Vila <sanvila@debian.org>  Sun, 18 May 2026 14:00:00 +0200\n"

	entry, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.NoError(t, err)
	require.Equal(t, "base-files", entry.Package)
	require.Equal(t, "13.7", entry.Version)
	require.Equal(t, "unstable", entry.Distribution)
	require.Equal(t, "low", entry.Urgency)
	require.Equal(t, "Sun, 18 May 2026 14:00:00 +0200", entry.Date)
}

func TestParseChangelogTopEntry_MultilineBody(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		"  [ Aurelien Jarno ]\n" +
		"  * first line\n" +
		"  * second line\n" +
		"\n" +
		"  [ Liu Jianqiang ]\n" +
		"  * third line\n" +
		"\n" +
		" -- Aurelien Jarno <aurel32@debian.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	entry, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.NoError(t, err)
	require.Equal(t, "glibc", entry.Package)
	require.Equal(t, "2.42-16", entry.Version)
	expectedBody := "  [ Aurelien Jarno ]\n" +
		"  * first line\n" +
		"  * second line\n" +
		"\n" +
		"  [ Liu Jianqiang ]\n" +
		"  * third line"
	require.Equal(t, expectedBody, entry.Body)
}

func TestParseChangelogTopEntry_TrailerWithDoubleSpaceInName(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		" -- A.  B. <ab@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	entry, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.NoError(t, err)
	require.Equal(t, "A.  B. <ab@example.org>", entry.Author)
	require.Equal(t, "Thu, 07 May 2026 00:25:31 +0200", entry.Date)
}

func TestParseChangelogTopEntry_UTF8(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		" -- Bjørn Ærø <bjorn@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	entry, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.NoError(t, err)
	require.Equal(t, "Bjørn Ærø <bjorn@example.org>", entry.Author)
	require.Equal(t, "Thu, 07 May 2026 00:25:31 +0200", entry.Date)
}

func TestParseChangelogTopEntry_OnlyTopEntry(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	entry, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.NoError(t, err)
	require.Equal(t, "Thu, 07 May 2026 00:25:31 +0200", entry.Date)
}

func TestParseChangelogTopEntry_Empty(t *testing.T) {
	t.Parallel()

	_, err := newChangelogParser(t, strings.NewReader("")).Next()
	require.ErrorIs(t, err, io.EOF)
}

func TestParseChangelogTopEntry_BlankLinesOnly(t *testing.T) {
	t.Parallel()

	_, err := newChangelogParser(t, strings.NewReader("\n\n\n")).Next()
	require.ErrorIs(t, err, io.EOF)
}

func TestParseChangelogTopEntry_MissingTrailer(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		"  * change\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "missing trailer")
}

func TestParseChangelogTopEntry_NoOpenParen(t *testing.T) {
	t.Parallel()

	data := "glibc 2.42-16) unstable; urgency=medium\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_NoCloseParen(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16 unstable; urgency=medium\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_ParensReversed(t *testing.T) {
	t.Parallel()

	data := "glibc )2.42-16( unstable; urgency=medium\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_EmptyName(t *testing.T) {
	t.Parallel()

	data := " (2.42-16) unstable; urgency=medium\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_EmptyVersion(t *testing.T) {
	t.Parallel()

	data := "glibc () unstable; urgency=medium\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_MissingDistribution(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) ; urgency=medium\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_MissingSemicolon(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable urgency=medium\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_MissingUrgency(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable;\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_UppercaseName(t *testing.T) {
	t.Parallel()

	data := "Glibc (2.42-16) unstable; urgency=medium\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestParseChangelogTopEntry_SingleSpaceTrailer(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		" -- A <a@example.org> Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog trailer")
}

func TestParseChangelogTopEntry_EmptyDate(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		" -- A <a@example.org>  \n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog trailer")
}

func TestParseChangelogTopEntry_TrailerMissingEmail(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		" -- A  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog trailer")
}

func TestParseChangelogTopEntry_TrailerEmailWithoutAtSign(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		" -- A <not-an-email>  Thu, 07 May 2026 00:25:31 +0200\n"

	_, err := newChangelogParser(t, strings.NewReader(data)).Next()
	require.ErrorContains(t, err, "invalid changelog trailer")
}

func TestNext_AdvancesAcrossEntries(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		"  * latest\n" +
		"\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n" +
		"\n" +
		"glibc (2.42-15) unstable; urgency=low\n" +
		"\n" +
		"  * older\n" +
		"\n" +
		" -- B <b@example.org>  Mon, 01 May 2026 00:00:00 +0000\n" +
		"\n" +
		"glibc (2.42-14) experimental; urgency=high\n" +
		"\n" +
		"  * even older\n" +
		"\n" +
		" -- C <c@example.org>  Sun, 24 Apr 2026 12:00:00 +0000\n"

	parser := newChangelogParser(t, strings.NewReader(data))
	first, err := parser.Next()
	require.NoError(t, err)
	require.Equal(t, "2.42-16", first.Version)
	require.Equal(t, "medium", first.Urgency)

	second, err := parser.Next()
	require.NoError(t, err)
	require.Equal(t, "2.42-15", second.Version)
	require.Equal(t, "low", second.Urgency)

	third, err := parser.Next()
	require.NoError(t, err)
	require.Equal(t, "2.42-14", third.Version)
	require.Equal(t, "experimental", third.Distribution)
	require.Equal(t, "high", third.Urgency)

	_, err = parser.Next()
	require.ErrorIs(t, err, io.EOF)
}

func TestNext_PropagatesParseErrorMidStream(t *testing.T) {
	t.Parallel()

	data := "glibc (2.42-16) unstable; urgency=medium\n" +
		"\n" +
		" -- A <a@example.org>  Thu, 07 May 2026 00:25:31 +0200\n" +
		"\n" +
		"junk header\n" +
		" -- B <b@example.org>  Mon, 01 May 2026 00:00:00 +0000\n"

	parser := newChangelogParser(t, strings.NewReader(data))
	_, err := parser.Next()
	require.NoError(t, err)
	_, err = parser.Next()
	require.ErrorContains(t, err, "invalid changelog header")
}

func TestNext_ReadErrorBeforeHeader(t *testing.T) {
	t.Parallel()

	r := &errReader{data: nil, failAt: 0, failErr: errors.New("read failed")}
	_, err := newChangelogParser(t, r).Next()
	require.ErrorContains(t, err, "read failed")
}

func TestNext_ReadErrorMidEntry(t *testing.T) {
	t.Parallel()

	header := "glibc (2.42-16) unstable; urgency=medium\n"
	r := &errReader{data: []byte(header), failAt: len(header), failErr: errors.New("mid-read failure")}
	_, err := newChangelogParser(t, r).Next()
	require.ErrorContains(t, err, "mid-read failure")
}

func TestFormat_Shape(t *testing.T) {
	t.Parallel()

	out := debian.ChangelogEntry{
		Package:      "glibc",
		Version:      "2.42-16+gl~deadbeef",
		Distribution: "UNRELEASED",
		Urgency:      "medium",
		Body:         "  * Rebuilt with gl.",
		Author:       "nobody <nobody@localhost>",
		Date:         "Thu, 07 May 2026 00:25:31 +0200",
	}.Format()

	require.True(t, strings.HasPrefix(out, "glibc (2.42-16+gl~deadbeef) UNRELEASED; urgency=medium\n"))
	require.True(t, strings.HasSuffix(out, "\n\n"))
	require.Contains(t, out, "  * Rebuilt with gl.\n")
	require.Contains(t, out, " -- nobody <nobody@localhost>  Thu, 07 May 2026 00:25:31 +0200\n")
}

func TestFormat_RoundTripsThroughParser(t *testing.T) {
	t.Parallel()

	in := debian.ChangelogEntry{
		Package:      "glibc",
		Version:      "2.42-16+gl~deadbeef",
		Distribution: "UNRELEASED",
		Urgency:      "medium",
		Body:         "  * Rebuilt with gl.",
		Author:       "nobody <nobody@localhost>",
		Date:         "Thu, 07 May 2026 00:25:31 +0200",
	}
	out := in.Format()

	parsed, err := newChangelogParser(t, strings.NewReader(out)).Next()
	require.NoError(t, err)
	require.Equal(t, in, parsed)
}

func TestFormat_DateIsByteIdentical(t *testing.T) {
	t.Parallel()

	dates := []string{
		"Thu, 07 May 2026 00:25:31 +0200",
		"Sun, 18 May 2026 14:00:00 +0200",
		"Mon, 26 Feb 2026 16:59:53 -0500",
	}
	for _, d := range dates {
		out := debian.ChangelogEntry{
			Package:      "pkg",
			Version:      "1.0",
			Distribution: "UNRELEASED",
			Urgency:      "medium",
			Body:         "  * b",
			Author:       "n <n@l>",
			Date:         d,
		}.Format()
		parsed, err := newChangelogParser(t, strings.NewReader(out)).Next()
		require.NoError(t, err)
		require.Equal(t, d, parsed.Date)
	}
}

func TestFormat_RoundTripsMultilineBody(t *testing.T) {
	t.Parallel()

	in := debian.ChangelogEntry{
		Package:      "glibc",
		Version:      "2.42-16",
		Distribution: "unstable",
		Urgency:      "medium",
		Body: "  [ Aurelien Jarno ]\n" +
			"  * first line\n" +
			"  * second line\n" +
			"\n" +
			"  [ Liu Jianqiang ]\n" +
			"  * third line",
		Author: "Aurelien Jarno <aurel32@debian.org>",
		Date:   "Thu, 07 May 2026 00:25:31 +0200",
	}
	out := in.Format()

	parsed, err := newChangelogParser(t, strings.NewReader(out)).Next()
	require.NoError(t, err)
	require.Equal(t, in, parsed)
}
