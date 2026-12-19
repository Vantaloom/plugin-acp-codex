package bridge

import (
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// A thread's commands (H8): each commandExecution item — its process id (what thread/backgroundTerminals/* name a
// background terminal by), when it started and the end of its output. Codex keeps sending
// item/commandExecution/outputDelta for a terminal left running in the background after the turn ended, so the bridge
// keeps collecting it here; the background-commands panel's tab reads it (_vantaloom/tasks/output).

const (
	// maxLoggedCommands: the latest commands kept per thread.
	maxLoggedCommands = 64
	// commandOutputKeep: how much of each command's output is kept (its end).
	commandOutputKeep = 256 << 10
)

type loggedCommand struct {
	itemID, processID, command string
	startedAtMs                int64
	out                        strings.Builder
	cut                        bool // output before out was dropped
}

type commandLog struct {
	byItem map[string]*loggedCommand
	order  []string
}

// commandLog is the session's log (made on first use); callers hold sess.mu.
func (s *bridgedSession) commandLog() *commandLog {
	if s.commands == nil {
		s.commands = &commandLog{byItem: map[string]*loggedCommand{}}
	}
	return s.commands
}

func (l *commandLog) get(itemID string) *loggedCommand {
	c := l.byItem[itemID]
	if c == nil {
		c = &loggedCommand{itemID: itemID, startedAtMs: time.Now().UnixMilli()}
		l.byItem[itemID] = c
		l.order = append(l.order, itemID)
		for len(l.order) > maxLoggedCommands {
			delete(l.byItem, l.order[0])
			l.order = l.order[1:]
		}
	}
	return c
}

// started records a command item (item/started; item/completed may bring the process id later).
func (l *commandLog) started(itemID, processID, command string) {
	if itemID == "" {
		return
	}
	c := l.get(itemID)
	if processID != "" {
		c.processID = processID
	}
	if command != "" {
		c.command = command
	}
}

func (l *commandLog) output(itemID, delta string) {
	if itemID == "" || delta == "" {
		return
	}
	c := l.get(itemID)
	c.out.WriteString(delta)
	if c.out.Len() > commandOutputKeep {
		kept := c.out.String()[c.out.Len()-commandOutputKeep:]
		c.out.Reset()
		c.out.WriteString(kept)
		c.cut = true
	}
}

// forTerminal is the command a background terminal came from: by the item id thread/backgroundTerminals/list names
// (the process id is noted on it, what tasks/output is asked by), else by its process id.
func (l *commandLog) forTerminal(itemID, processID string) *loggedCommand {
	if c := l.byItem[itemID]; c != nil {
		if processID != "" {
			c.processID = processID
		}
		return c
	}
	return l.byProcess(processID)
}

func (l *commandLog) byProcess(processID string) *loggedCommand {
	if processID == "" {
		return nil
	}
	for i := len(l.order) - 1; i >= 0; i-- {
		if c := l.byItem[l.order[i]]; c != nil && c.processID == processID {
			return c
		}
	}
	return nil
}

// tail is the end of the output (maxBytes 0 = the default), from a line start when cut; `\r\n` becomes `\n`.
func (c *loggedCommand) tail(maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		maxBytes = acp.AgentTaskOutputDefaultTail
	}
	text, cut := c.out.String(), c.cut
	if len(text) > maxBytes {
		text, cut = text[len(text)-maxBytes:], true
	}
	if cut {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	return strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\r\n", "\n"), cut
}
