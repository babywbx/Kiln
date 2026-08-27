package egress

import (
	"bytes"
	"os"
	"sync"
)

const (
	ffmpegLogLimit = 1 << 20
	ffmpegTailSize = 4096
)

type ffmpegStderr struct {
	mu      sync.Mutex
	file    *os.File
	written int
	recent  bytes.Buffer
}

func (s *ffmpegStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := len(p)
	suffix := p[max(0, n-ffmpegTailSize):]
	s.recent.Next(max(0, s.recent.Len()+len(suffix)-ffmpegTailSize))
	s.recent.Write(suffix)

	if s.written+n > ffmpegLogLimit {
		if err := s.file.Truncate(0); err != nil {
			return 0, err
		}
		s.written = 0
		if n < s.recent.Len() {
			p = s.recent.Bytes()
		} else if n > ffmpegLogLimit {
			p = p[n-ffmpegLogLimit:]
		}
	}
	if _, err := s.file.WriteAt(p, int64(s.written)); err != nil {
		return 0, err
	}
	s.written += len(p)
	return n, nil
}

func (s *ffmpegStderr) tail() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	msg := bytes.TrimSpace(s.recent.Bytes())
	return string(msg[max(0, len(msg)-2000):])
}
