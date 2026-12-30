package maintainer

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/debian"
)

type sourceList struct {
	Sources   []sourceFile `yaml:"sources"`
	Packaging sourceFile   `yaml:"packaging"`
}

type sourceFile struct {
	Name string   `yaml:"name"`
	Hash string   `yaml:"hash"`
	URLs []string `yaml:"urls"`
}

func readSourceList(path string) (sourceList, error) {
	var sources sourceList
	err := readYAML(path, &sources)
	if err != nil {
		return sourceList{}, err
	}

	return sources, nil
}

func (l sourceList) write(path string) error {
	var text strings.Builder
	if len(l.Sources) > 0 {
		_, _ = text.WriteString("sources:\n")
	}
	for _, f := range l.Sources {
		_, _ = text.WriteString(f.format("  - ", "    "))
	}
	_, _ = text.WriteString("packaging:\n" + l.Packaging.format("  ", "  "))

	err := os.WriteFile(path, []byte(text.String()), 0o644)
	if err != nil {
		return fmt.Errorf("cannot write sources: %w", err)
	}

	return nil
}

func (f sourceFile) format(firstIndent, indent string) string {
	var text strings.Builder
	_, _ = fmt.Fprintf(&text, "%sname: %q\n%shash: %q\n%surls:\n", firstIndent, f.Name, indent, f.Hash, indent)
	for _, url := range f.URLs {
		_, _ = fmt.Fprintf(&text, "%s  - %q\n", indent, url)
	}

	return text.String()
}

type toolLock struct {
	name      string
	toolsPath string
	depsPath  string
	resolve   func(*debian.Index, *debian.Resolver) (*debian.Index, error)
}

func (l toolLock) readIndices(arches []string) ([]toolIndex, error) {
	var list toolList
	err := readYAML(l.toolsPath, &list)
	if err != nil {
		return nil, err
	}

	hashes := make(map[string]string)
	err = readYAML(l.depsPath, &hashes)
	if err != nil {
		return nil, err
	}

	indices := make([]toolIndex, 0, len(arches))
	for _, arch := range arches {
		hash, ok := hashes[arch]
		if !ok {
			return nil, fmt.Errorf("%q has no entry for arch %q", l.depsPath, arch)
		}

		indices = append(indices, toolIndex{
			name:  l.name,
			tools: list.forArch(arch),
			hash:  hash,
		})
	}

	return indices, nil
}

func (l toolLock) write(ctx context.Context, store cas.CAS, list toolList, arches []string, debs map[string]deb) error {
	hashes := make(map[string]string, len(arches))
	for _, arch := range arches {
		text, err := toolIndex{
			tools: list.forArch(arch),
		}.format(debs)
		if err != nil {
			return err
		}

		hashes[arch], err = cas.PutFrom(ctx, store, strings.NewReader(text), true)
		if err != nil {
			return fmt.Errorf("cannot put index: %w", err)
		}
	}

	err := writeYAML(l.toolsPath, list)
	if err != nil {
		return err
	}

	return writeYAML(l.depsPath, hashes)
}

func writeYAML(path string, content any) error {
	raw, err := yaml.Marshal(content)
	if err != nil {
		return fmt.Errorf("cannot encode %q: %w", path, err)
	}

	err = os.WriteFile(path, raw, 0o644)
	if err != nil {
		return fmt.Errorf("cannot write file: %w", err)
	}

	return nil
}

type toolList struct {
	Tools []tool `yaml:"tools"`
}

type tool struct {
	Name    string     `yaml:"name"`
	Version string     `yaml:"version"`
	Files   []toolFile `yaml:"files"`
}

type toolFile struct {
	Arch   string   `yaml:"arch"`
	SHA256 string   `yaml:"sha256"`
	URLs   []string `yaml:"urls"`
}

func (l toolList) forArch(arch string) []tool {
	var tools []tool
	for _, t := range l.Tools {
		for _, f := range t.Files {
			if f.Arch != arch && f.Arch != "all" {
				continue
			}

			tools = append(tools, tool{
				Name:    t.Name,
				Version: t.Version,
				Files:   []toolFile{f},
			})
		}
	}
	slices.SortFunc(tools, compareTools)

	return tools
}

func compareTools(a, b tool) int {
	return cmp.Compare(a.Name, b.Name)
}

func readYAML(path string, content any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read file: %w", err)
	}

	err = yaml.Unmarshal(raw, content)
	if err != nil {
		return fmt.Errorf("cannot parse %q: %w", path, err)
	}

	return nil
}
