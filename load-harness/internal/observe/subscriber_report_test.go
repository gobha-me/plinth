package observe

import (
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestConfiguredSubscriberReport(t *testing.T) {
	const (
		delivered = "sub 0 observed=8 maxSeq=7 gap=0 p99lag=2ms"
		silent    = "sub 1 observed=0 maxSeq=0 gap=8 p99lag=0s"
	)
	for _, tc := range []struct {
		name          string
		emitted       int
		subscribers   int
		deliveredTo   []int
		wantObserved  string
		wantEmitted   string
		wantAverage   string
		wantLag       string
		wantRows      []string
		compareLegacy bool
	}{
		{
			name: "all delivered", emitted: 8, subscribers: 2, deliveredTo: []int{1, 0},
			wantObserved: "16", wantEmitted: "8", wantAverage: "8 (ratio 1.0000)", wantLag: "2ms",
			wantRows:      []string{delivered, "sub 1 observed=8 maxSeq=7 gap=0 p99lag=2ms"},
			compareLegacy: true,
		},
		{
			name: "one silent", emitted: 8, subscribers: 2, deliveredTo: []int{0},
			wantObserved: "8", wantEmitted: "8", wantAverage: "4 (ratio 0.5000)", wantLag: "2ms",
			wantRows: []string{delivered, silent},
		},
		{
			name: "all silent", emitted: 8, subscribers: 2,
			wantObserved: "0", wantEmitted: "8", wantAverage: "0 (ratio 0.0000)",
			wantRows: []string{"sub 0 observed=0 maxSeq=0 gap=8 p99lag=0s", silent},
		},
		{
			name: "no emissions", subscribers: 2, wantObserved: "0",
			wantRows: []string{
				"sub 0 observed=0 maxSeq=0 gap=0 p99lag=0s",
				"sub 1 observed=0 maxSeq=0 gap=0 p99lag=0s",
			},
		},
		{name: "no fleet configured", emitted: 8, wantObserved: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewSubscriberRecorder()
			for _, id := range tc.deliveredTo {
				for seq := int64(0); seq < 8; seq++ {
					r.Observe(SubscriberObs{
						SubscriberID: id, Seq: seq, EmitStartedAt: 10, ReceivedAtUnix: 12,
					})
				}
			}
			output := captureSubscriberReport(t, func() {
				r.PrintForSubscribers(tc.emitted, tc.subscribers)
			})
			for _, field := range []struct{ name, want string }{
				{"notifies observed", tc.wantObserved},
				{"emitted (producer)", tc.wantEmitted},
				{"avg observed/sub", tc.wantAverage},
				{"lag p99", tc.wantLag},
			} {
				var got string
				for _, line := range strings.Split(output, "\n") {
					name, value, ok := strings.Cut(line, ":")
					if ok && strings.TrimSpace(name) == field.name {
						got = strings.TrimSpace(value)
						break
					}
				}
				if got != field.want {
					t.Errorf("%s = %q, want %q", field.name, got, field.want)
				}
			}
			var rows []string
			for _, line := range strings.Split(output, "\n") {
				line = strings.Join(strings.Fields(line), " ")
				if strings.HasPrefix(line, "sub ") {
					rows = append(rows, line)
				}
			}
			if !reflect.DeepEqual(rows, tc.wantRows) {
				t.Errorf("subscriber rows = %q, want %q", rows, tc.wantRows)
			}
			if tc.compareLegacy {
				legacy := captureSubscriberReport(t, func() { r.Print(tc.emitted) })
				if output != legacy {
					t.Errorf("configured report differs from Print with all subscribers observed\nconfigured:%s\nPrint:%s", output, legacy)
				}
			}
		})
	}
}

// These tests stay serial because the report writes to process-wide stdout.
func captureSubscriberReport(t *testing.T, print func()) string {
	t.Helper()
	output, err := os.CreateTemp(t.TempDir(), "report")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	stdout := os.Stdout
	os.Stdout = output
	defer func() { os.Stdout = stdout }()
	print()
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(output)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
