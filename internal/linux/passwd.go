package linux

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"syscall"
)

// FileEditor edits a file.
type FileEditor interface {
	EditFile(ctx context.Context, path string, edit func(io.Reader, io.Writer) error) error
}

// InsertPasswdEntry inserts entry into the passwd-style file at path. It is an error if the ID is already present.
func InsertPasswdEntry(ctx context.Context, e FileEditor, path, entry string, idCol int) error {
	entryFields := strings.Split(entry, ":")
	if len(entryFields) < idCol {
		return errors.New("invalid entry")
	}

	id, err := strconv.Atoi(entryFields[idCol-1])
	if err != nil {
		return fmt.Errorf("invalid ID: %w", err)
	}

	err = e.EditFile(ctx, path, func(r io.Reader, w io.Writer) error {
		sc := bufio.NewScanner(r)
		var lines []string
		var inserted bool

		for sc.Scan() {
			line := sc.Text()

			fields := strings.Split(line, ":")
			if len(fields) < idCol {
				return errors.New("invalid line")
			}

			lineID, inErr := strconv.Atoi(fields[idCol-1])
			if inErr != nil {
				return fmt.Errorf("invalid ID: %w", inErr)
			}
			if lineID == id {
				return errors.New("id already present")
			}

			if !inserted && lineID > id {
				lines = append(lines, entry)
				inserted = true
			}
			lines = append(lines, line)
		}
		inErr := sc.Err()
		if inErr != nil {
			return fmt.Errorf("cannot read: %w", inErr)
		}
		if !inserted {
			lines = append(lines, entry)
		}

		for _, line := range lines {
			_, inErr = fmt.Fprintln(w, line)
			if inErr != nil && !errors.Is(inErr, syscall.EPIPE) {
				return fmt.Errorf("cannot write: %w", inErr)
			}
		}

		return nil
	})

	return err
}
