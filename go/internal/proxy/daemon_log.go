package proxy

import (
	"io"
	"os"
)

// LogChunk is a piece of the daemon log; pass Next as since to get what follows.
type LogChunk struct {
	Next int64  `json:"next"`
	Text string `json:"text"`
}

const logTail = 64 << 10

// readLog reads the log from byte since. A negative since, or one past the
// end after the log was cut, gives the last 64 KB.
func readLog(since int64) (*LogChunk, error) {
	f, err := os.Open(LogPath())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	if since < 0 || since > size {
		since = max(0, size-logTail)
	}
	data, err := io.ReadAll(io.NewSectionReader(f, since, size-since))
	if err != nil {
		return nil, err
	}
	return &LogChunk{Next: size, Text: string(data)}, nil
}
