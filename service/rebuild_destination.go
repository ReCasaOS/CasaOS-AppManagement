package service

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
)

// The destination a rebuild reads from is in rclone's configuration, and restoring the box
// puts the old box's configuration over it: under another name, with a token since
// expired, or not at all. Its sections are taken before and written back after, by hand,
// as text: rclone's own calls do not give a secret back to write it again.

// rcloneSection is one remote of the file: its name and its lines, header included.
type rcloneSection struct {
	name  string
	lines []string
}

// rcloneSections splits the file; what stands before the first remote is a section with no
// name. Blank lines are the separators and are not kept in a section.
func rcloneSections(conf []byte) []rcloneSection {
	sections := []rcloneSection{{}}
	for _, line := range strings.Split(strings.ReplaceAll(string(conf), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			sections = append(sections, rcloneSection{name: trimmed[1 : len(trimmed)-1]})
		}
		sections[len(sections)-1].lines = append(sections[len(sections)-1].lines, line)
	}

	return sections
}

func writeRcloneSections(sections []rcloneSection) []byte {
	var out bytes.Buffer
	for _, section := range sections {
		if len(section.lines) == 0 {
			continue
		}
		out.WriteString(strings.Join(section.lines, "\n") + "\n\n")
	}

	return out.Bytes()
}

// keepDestination is the sections of the destination called name: its remote and, when it
// has one, the remote underneath it.
func keepDestination(conf []byte, name string) ([]byte, error) {
	remote := rclone.DestinationPrefix + name
	var kept []rcloneSection
	found := false
	for _, section := range rcloneSections(conf) {
		if section.name == remote || section.name == remote+rclone.RawSuffix {
			kept = append(kept, section)
			found = found || section.name == remote
		}
	}
	if !found {
		return nil, fmt.Errorf("the destination `%s` is not in rclone's configuration", name)
	}

	return writeRcloneSections(kept), nil
}

// putDestinationBack is conf with the kept sections in place of any of the same name.
func putDestinationBack(conf, kept []byte) []byte {
	ours := map[string]bool{}
	for _, section := range rcloneSections(kept) {
		ours[section.name] = section.name != ""
	}
	var rest []rcloneSection
	for _, section := range rcloneSections(conf) {
		if !ours[section.name] {
			rest = append(rest, section)
		}
	}

	return append(writeRcloneSections(rest), kept...)
}
