package execenv

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gardenlinux/gl/internal/cmd"
)

type idRange struct {
	Start int
	Count int
}

type idMap struct {
	Inner int
	Outer int
	Count int
}

func applyMap(ctx context.Context, pid, count int) error {
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("cannot determine current user: %w", err)
	}

	requested := []idRange{
		{
			Start: 1,
			Count: count - 1,
		},
	}

	var uidMap []idMap
	uidMap, err = computeMap(ctx, u.Username, requested, false)
	if err != nil {
		return fmt.Errorf("cannot compute UID map: %w", err)
	}
	uidMap = append([]idMap{
		{
			Inner: 0,
			Outer: os.Getuid(),
			Count: 1,
		},
	}, uidMap...)

	err = writeMap(ctx, pid, uidMap, false)
	if err != nil {
		return fmt.Errorf("cannot write UID map: %w", err)
	}

	var gidMap []idMap
	gidMap, err = computeMap(ctx, u.Username, requested, true)
	if err != nil {
		return fmt.Errorf("cannot compute GID map: %w", err)
	}
	gidMap = append([]idMap{
		{
			Inner: 0,
			Outer: os.Getgid(),
			Count: 1,
		},
	}, gidMap...)

	err = writeMap(ctx, pid, gidMap, true)
	if err != nil {
		return fmt.Errorf("cannot write GID map: %w", err)
	}

	return nil
}

func computeMap(ctx context.Context, username string, requested []idRange, group bool) ([]idMap, error) {
	subIDs, err := getSubIDs(ctx, username, group)
	if err != nil {
		return nil, fmt.Errorf("cannot get subordinate IDs: %w", err)
	}
	if len(subIDs) == 0 {
		kind := "UID"
		if group {
			kind = "GID"
		}

		return nil, fmt.Errorf("no subordinate %s ranges", kind)
	}

	var ownIDMap []idMap
	ownIDMap, err = getOwnIDMap(group)
	if err != nil {
		return nil, fmt.Errorf("cannot get own ID map: %w", err)
	}

	return allocateMap(subIDs, ownIDMap, requested, group)
}

func getSubIDs(ctx context.Context, username string, group bool) ([]idRange, error) {
	args := []string{username}
	if group {
		args = []string{"-g", username}
	}

	var out bytes.Buffer
	err := cmd.Exec(ctx, nil, &cmd.Opts{
		Stdout: &out,
	}, "getsubids", args...)
	if err != nil {
		return nil, fmt.Errorf("cannot run getsubids: %w", err)
	}

	var ranges []idRange
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 4 {
			return nil, errors.New("cannot run getsubids: unexpected field count")
		}

		var start, count int
		start, err = strconv.Atoi(fields[2])
		if err != nil {
			return nil, fmt.Errorf("cannot run getsubids: %w", err)
		}
		count, err = strconv.Atoi(fields[3])
		if err != nil {
			return nil, fmt.Errorf("cannot run getsubids: %w", err)
		}

		ranges = append(ranges, idRange{
			Start: start,
			Count: count,
		})
	}
	err = sc.Err()
	if err != nil {
		return nil, fmt.Errorf("cannot run getsubids: %w", err)
	}

	return ranges, nil
}

func getOwnIDMap(group bool) ([]idMap, error) {
	name := "uid_map"
	if group {
		name = "gid_map"
	}

	f, err := os.Open(filepath.Join("/proc/self", name))
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", name, err)
	}
	defer func() {
		_ = f.Close()
	}()

	var maps []idMap
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 3 {
			return nil, fmt.Errorf("cannot read %s: unexpected field count", name)
		}

		var inner, outer, count int
		inner, err = strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", name, err)
		}
		outer, err = strconv.Atoi(fields[1])
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", name, err)
		}
		count, err = strconv.Atoi(fields[2])
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", name, err)
		}

		maps = append(maps, idMap{
			Inner: inner,
			Outer: outer,
			Count: count,
		})
	}
	err = sc.Err()
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", name, err)
	}

	err = f.Close()
	if err != nil {
		return nil, fmt.Errorf("cannot close %s: %w", name, err)
	}

	return maps, nil
}

func allocateMap(subIDs []idRange, ownIDMap []idMap, requested []idRange, group bool) ([]idMap, error) {
	var usable []idRange
	for _, r := range subIDs {
		for _, m := range ownIDMap {
			rEnd := r.Start + r.Count
			mEnd := m.Outer + m.Count

			start := max(r.Start, m.Outer)
			end := min(rEnd, mEnd)

			if start < end {
				usable = append(usable, idRange{
					Start: start,
					Count: end - start,
				})
			}
		}
	}
	if len(usable) == 0 {
		kind := "UID"
		if group {
			kind = "GID"
		}

		return nil, fmt.Errorf("no usable subordinate %s ranges", kind)
	}

	var result []idMap
	outerIdx := 0
	var outerOffset int
	for _, inner := range requested {
		innerRemaining := inner.Count
		innerPos := inner.Start

		for innerRemaining > 0 {
			if outerIdx >= len(usable) {
				return nil, errors.New("not enough subordinate IDs available")
			}

			outer := usable[outerIdx]
			outerStart := outer.Start + outerOffset
			outerFree := outer.Count - outerOffset
			cnt := min(innerRemaining, outerFree)

			result = append(result, idMap{
				Inner: innerPos,
				Outer: outerStart,
				Count: cnt,
			})

			innerPos += cnt
			innerRemaining -= cnt
			outerOffset += cnt

			if outerOffset >= outer.Count {
				outerIdx++
				outerOffset = 0
			}
		}
	}

	return result, nil
}

func writeMap(ctx context.Context, pid int, mp []idMap, group bool) error {
	bin := "newuidmap"
	if group {
		bin = "newgidmap"
	}

	args := make([]string, 0, len(mp)*3+1)
	args = append(args, strconv.Itoa(pid))
	for _, m := range mp {
		args = append(args, strconv.Itoa(m.Inner), strconv.Itoa(m.Outer), strconv.Itoa(m.Count))
	}

	err := cmd.Exec(ctx, nil, nil, bin, args...)
	if err != nil {
		return fmt.Errorf("cannot run %s: %w", bin, err)
	}

	return nil
}
