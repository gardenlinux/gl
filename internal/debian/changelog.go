package debian

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// ChangelogParser scans a debian/changelog stream one entry at a time.
type ChangelogParser struct {
	grammar *ChangelogGrammar
	sc      *bufio.Scanner
}

// ChangelogGrammar holds the compiled regexes that recognise a debian/changelog stream.
type ChangelogGrammar struct {
	headerRegex  *regexp.Regexp
	trailerRegex *regexp.Regexp
}

// NewChangelogGrammar compiles the changelog regexes.
func NewChangelogGrammar() (*ChangelogGrammar, error) {
	headerRegex, err := regexp.Compile(`^([a-z0-9][a-z0-9.+\-]+)\s+\(([^()\s]+)\)\s+(\S+)\s*;.*\burgency=([^,;\s]+)`)
	if err != nil {
		return nil, fmt.Errorf("cannot compile changelog header regex: %w", err)
	}

	var trailerRegex *regexp.Regexp
	trailerRegex, err = regexp.Compile(`^ -- (.+?<[^@>]+@[^>]+>) {2}(\S.*?)\s*$`)
	if err != nil {
		return nil, fmt.Errorf("cannot compile changelog trailer regex: %w", err)
	}

	return &ChangelogGrammar{
		headerRegex:  headerRegex,
		trailerRegex: trailerRegex,
	}, nil
}

// NewParser returns a parser positioned at the first entry of r.
func (g *ChangelogGrammar) NewParser(r io.Reader) *ChangelogParser {
	return &ChangelogParser{
		grammar: g,
		sc:      bufio.NewScanner(r),
	}
}

// ChangelogEntry models one debian/changelog stanza per Debian Policy §4.4.
type ChangelogEntry struct {
	Package      string
	Version      string
	Distribution string
	Urgency      string
	Body         string
	Author       string
	Date         string
}

// Format renders e in the canonical Debian Policy §4.4 layout.
func (e ChangelogEntry) Format() string {
	return fmt.Sprintf("%s (%s) %s; urgency=%s\n\n%s\n -- %s  %s\n\n", e.Package, e.Version, e.Distribution, e.Urgency, e.Body, e.Author,
		e.Date)
}

// Next returns the next entry from r, or io.EOF when no more entries remain.
func (p *ChangelogParser) Next() (ChangelogEntry, error) {
	var header string
	for p.sc.Scan() {
		line := p.sc.Text()
		if line == "" {
			continue
		}

		header = line

		break
	}
	if header == "" {
		err := p.sc.Err()
		if err != nil {
			return ChangelogEntry{}, fmt.Errorf("cannot read changelog: %w", err)
		}

		return ChangelogEntry{}, io.EOF
	}

	match := p.grammar.headerRegex.FindStringSubmatch(header)
	if match == nil {
		return ChangelogEntry{}, fmt.Errorf("invalid changelog header %q", header)
	}
	pkg, version, distribution, urgency := match[1], match[2], match[3], match[4]

	var body strings.Builder
	var trailer string
	for p.sc.Scan() {
		line := p.sc.Text()
		if strings.HasPrefix(line, " -- ") {
			trailer = line

			break
		}

		_, _ = body.WriteString(line)
		_ = body.WriteByte('\n')
	}
	if trailer == "" {
		err := p.sc.Err()
		if err != nil {
			return ChangelogEntry{}, fmt.Errorf("cannot read changelog: %w", err)
		}

		return ChangelogEntry{}, errors.New("missing trailer in changelog entry")
	}

	match = p.grammar.trailerRegex.FindStringSubmatch(trailer)
	if match == nil {
		return ChangelogEntry{}, fmt.Errorf("invalid changelog trailer %q", trailer)
	}
	author, date := match[1], match[2]

	return ChangelogEntry{
		Package:      pkg,
		Version:      version,
		Distribution: distribution,
		Urgency:      urgency,
		Body:         strings.Trim(body.String(), "\n"),
		Author:       author,
		Date:         date,
	}, nil
}
