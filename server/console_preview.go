package server

import (
	"slices"
	"sync"

	"github.com/reviactyl/agent/config"
)

const (
	previewLines = 24
	previewBytes = 8192
)

type consolePreview struct {
	mu    sync.Mutex
	lines []string
	size  int
}

func (p *consolePreview) append(line []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for len(p.lines) > 0 && (len(p.lines) >= previewLines || p.size+len(line) > previewBytes) {
		p.size -= len(p.lines[0])
		p.lines[0] = ""
		p.lines = p.lines[1:]
	}
	if len(line) <= previewBytes {
		p.lines = append(p.lines, string(line))
		p.size += len(line)
	}
}

func (p *consolePreview) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lines = nil
	p.size = 0
}

func (s *Server) ConsolePreview() []string {
	if !s.IsRunning() || s.IsSuspended() || s.IsInstalling() || s.IsTransferring() {
		return nil
	}
	p := &s.preview
	p.mu.Lock()
	defer p.mu.Unlock()
	count := min(len(p.lines), max(0, config.Get().System.WebsocketLogCount))
	return slices.Clone(p.lines[len(p.lines)-count:])
}
