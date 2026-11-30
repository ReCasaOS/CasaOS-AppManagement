package restic

import (
	"errors"
	"io"
	"testing"
)

func TestAStatusLineBecomesStats(t *testing.T) {
	stats, ok := parseStatus([]byte(`{"message_type":"status","seconds_elapsed":10,"seconds_remaining":56,"percent_done":0.61,` +
		`"total_files":25488,"files_done":9812,"total_bytes":1926565931,"bytes_done":1182844747,"current_files":["/DATA/x.jpg"]}`), new(bool))

	if !ok {
		t.Fatal("a status line is a status")
	}
	if stats.Bytes != 1182844747 || stats.TotalBytes != 1926565931 || stats.Files != 9812 || stats.TotalFiles != 25488 ||
		stats.Speed != 118284474 || stats.ETA == nil || *stats.ETA != 56 || stats.Current != "/DATA/x.jpg" {
		t.Fatalf("stats: %+v", stats)
	}
}

func TestTotalsStayUnknownWhileResticScans(t *testing.T) {
	stats, ok := parseStatus([]byte(`{"message_type":"status","seconds_elapsed":3,"total_files":120,"files_done":5,"total_bytes":9000,"bytes_done":300}`), new(bool))

	if !ok {
		t.Fatal("a status line is a status")
	}
	if stats.TotalBytes != 0 || stats.TotalFiles != 0 || stats.ETA != nil {
		t.Fatalf("totals are a guess while restic still scans: %+v", stats)
	}
	if stats.Bytes != 300 || stats.Files != 5 || stats.Speed != 100 {
		t.Fatalf("what is done is known: %+v", stats)
	}
}

// restic leaves seconds_remaining out once it reaches 0: the last seconds of a backup must not
// read as a scan that starts again.
func TestTotalsStayKnownWhenResticHasNoSecondsLeft(t *testing.T) {
	scanned := false
	parseStatus([]byte(`{"message_type":"status","seconds_elapsed":9,"seconds_remaining":1,"total_files":120,"files_done":110,"total_bytes":9000,"bytes_done":8000}`), &scanned)
	stats, ok := parseStatus([]byte(`{"message_type":"status","seconds_elapsed":10,"total_files":120,"files_done":120,"total_bytes":9000,"bytes_done":9000}`), &scanned)

	if !ok {
		t.Fatal("a status line is a status")
	}
	if stats.TotalBytes != 9000 || stats.TotalFiles != 120 || stats.ETA == nil || *stats.ETA != 0 {
		t.Fatalf("the scan was over, the totals are known and nothing is left: %+v", stats)
	}
}

// flakyReader fails once, then has more to say.
type flakyReader struct{ reads []string }

func (r *flakyReader) Read(p []byte) (int, error) {
	if len(r.reads) == 0 {
		return 0, io.EOF
	}
	next := r.reads[0]
	r.reads = r.reads[1:]
	if next == "" {
		return 0, errors.New("read failed")
	}

	return copy(p, next), nil
}

// restic blocks on a pipe nobody reads: after a failed read, what it still prints is read too.
func TestStdoutIsReadToTheEndAfterAFailedRead(t *testing.T) {
	reader := &flakyReader{reads: []string{"a\n", "", "b\n", "c\n"}}
	lines := []string{}

	readLines(reader, func(line []byte) { lines = append(lines, string(line)) })

	if len(reader.reads) != 0 {
		t.Fatalf("left unread: %q", reader.reads)
	}
	if len(lines) != 1 || lines[0] != "a" {
		t.Fatalf("lines before the failure are handed on, none after: %q", lines)
	}
}

func TestOtherLinesAreNotStatus(t *testing.T) {
	for _, line := range []string{`{"message_type":"summary","files_new":3}`, `not json`, ``, `{"message_type":"status"`} {
		if _, ok := parseStatus([]byte(line), new(bool)); ok {
			t.Fatalf("%q is not a status", line)
		}
	}
}

// restic --json says its errors in JSON on stderr; the history must read the message.
func TestResticErrorsSayTheirMessageNotTheirJSON(t *testing.T) {
	stderr := `{"message_type":"error","error":{"message":"open /x: permission denied"},"during":"archival","item":"/x"}` + "\n" +
		`{"message_type":"exit_error","code":10,"message":"Fatal: repository does not exist: unable to open config file"}` + "\n"

	if got := resticMessage(stderr); got != "open /x: permission denied\nFatal: repository does not exist: unable to open config file" {
		t.Fatalf("got %q", got)
	}
	if got := resticMessage("Fatal: wrong password\n"); got != "Fatal: wrong password" {
		t.Fatalf("plain text stays as it is: %q", got)
	}
}
