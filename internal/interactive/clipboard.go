package interactive

import (
	"bytes"
	"context"
	"net"
	"time"
	"unicode/utf8"

	"github.com/iaia/telegramgw/internal/protocol"
	"github.com/jezek/xgb"
	x "github.com/jezek/xgb/xproto"
)

// TigerVNC clipboard sync stays disabled. Each explicit request owns a tiny,
// unmapped window on this session's X server for the duration of one shortcut.
// No global DISPLAY, helper processes, files, shell arguments or agent tools.
type xClipboard struct {
	path, cookie string
}

type selection struct {
	conn                     *xgb.Conn
	win                      x.Window
	clipboard, targets, utf8 x.Atom
}

// Text frames on the controller socket are either "copy" or "paste\n" plus
// plain UTF-8. Never include pasted data or an underlying error in a reply.
func (d xClipboard) transfer(parent context.Context, socket net.Conn, request []byte) ([]byte, error) {
	if !protocol.ValidBrowserClipboardFrame(request, true) {
		return nil, errInvalidRFB
	}
	text, paste := bytes.CutPrefix(request, []byte("paste\n"))
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(ctx, "unix", d.path)
	if err != nil {
		return []byte("unavailable"), nil
	}
	deadline, _ := ctx.Deadline()
	_ = raw.SetDeadline(deadline.Add(time.Second))
	c, err := xgb.NewConnNetWithCookieHex(raw, d.cookie)
	if err != nil {
		raw.Close()
		return []byte("unavailable"), nil
	}
	stop := context.AfterFunc(ctx, c.Close)
	defer func() {
		if stop() {
			c.Close()
		}
	}()
	s, err := ownClipboard(c)
	if err != nil || ctx.Err() != nil {
		return []byte("unavailable"), nil
	}
	key := byte('c')
	if paste {
		key = 'v'
	}
	// The only generated RFB input is Ctrl+C or Ctrl+V. In particular,
	// newlines and tabs in a password cannot become Enter or Tab keystrokes.
	keys := []byte{
		4, 1, 0, 0, 0, 0, 0xff, 0xe3,
		4, 1, 0, 0, 0, 0, 0, key,
		4, 0, 0, 0, 0, 0, 0, key,
		4, 0, 0, 0, 0, 0, 0xff, 0xe3,
	}
	if err := writeRFBPacket(socket, keys); err != nil {
		return nil, err
	}
	if paste {
		return s.paste(text, cancel), nil
	}
	return s.copy(), nil
}

func ownClipboard(c *xgb.Conn) (selection, error) {
	s := selection{conn: c}
	win, err := x.NewWindowId(c)
	if err != nil {
		return s, err
	}
	s.win = win
	root := x.Setup(c).DefaultScreen(c)
	if err = x.CreateWindowChecked(c, 0, win, root.Root, 0, 0, 1, 1, 0, x.WindowClassInputOnly, 0, 0, nil).Check(); err != nil {
		return s, err
	}
	for name, atom := range map[string]*x.Atom{"CLIPBOARD": &s.clipboard, "TARGETS": &s.targets, "UTF8_STRING": &s.utf8} {
		reply, err := x.InternAtom(c, false, uint16(len(name)), name).Reply()
		if err != nil {
			return s, err
		}
		*atom = reply.Atom
	}
	// For Copy, own an empty selection first. Only a fresh owner after
	// Ctrl+C may supply text, never the previous contents of the clipboard.
	return s, x.SetSelectionOwnerChecked(c, win, s.clipboard, x.TimeCurrentTime).Check()
}

func (s selection) copy() []byte {
	c := s.conn
	requested := false
	for {
		ev, err := c.WaitForEvent()
		if err != nil || ev == nil {
			return []byte("empty")
		}
		switch e := ev.(type) {
		case x.SelectionClearEvent:
			if e.Owner != s.win || e.Selection != s.clipboard {
				continue
			}
			if x.ConvertSelectionChecked(c, s.win, s.clipboard, s.utf8, s.clipboard, x.TimeCurrentTime).Check() != nil {
				return []byte("unavailable")
			}
			requested = true
		case x.SelectionNotifyEvent:
			if !requested || e.Requestor != s.win || e.Selection != s.clipboard || e.Target != s.utf8 || e.Property != s.clipboard {
				return []byte("empty")
			}
			p, err := x.GetProperty(c, true, s.win, s.clipboard, x.GetPropertyTypeAny, 0, protocol.BrowserClipboardLimit/4).Reply()
			if err != nil || p.Format != 8 || p.Type != s.utf8 {
				return []byte("empty")
			}
			if p.BytesAfter != 0 {
				return []byte("too-large")
			}
			if len(p.Value) == 0 || !utf8.Valid(p.Value) || bytes.IndexByte(p.Value, 0) >= 0 {
				return []byte("empty")
			}
			return append([]byte("copied\n"), p.Value...)
		}
	}
}

// Chromium requests the selection more than once for a single paste. Permit
// that burst from the same window, then drop ownership before acknowledging
// the paste or processing the next input. The overall deadline still applies.
func (s selection) paste(text []byte, release context.CancelFunc) []byte {
	const quiet = 250 * time.Millisecond
	c := s.conn
	var recipient x.Window
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		ev, err := c.WaitForEvent()
		if err != nil || ev == nil {
			if recipient != 0 && err == nil {
				return []byte("pasted")
			}
			return []byte("unavailable")
		}
		if _, lost := ev.(x.SelectionClearEvent); lost {
			return []byte("unavailable")
		}
		req, ok := ev.(x.SelectionRequestEvent)
		if !ok || req.Owner != s.win || req.Selection != s.clipboard {
			continue
		}
		prop := req.Property
		if prop == x.AtomNone {
			prop = req.Target
		}
		reply := x.SelectionNotifyEvent{Requestor: req.Requestor, Selection: req.Selection, Target: req.Target, Time: req.Time}
		switch {
		case req.Target == s.targets:
			atoms := make([]byte, 8)
			xgb.Put32(atoms, uint32(s.targets))
			xgb.Put32(atoms[4:], uint32(s.utf8))
			if x.ChangePropertyChecked(c, x.PropModeReplace, req.Requestor, prop, x.AtomAtom, 32, 2, atoms).Check() != nil {
				return []byte("unavailable")
			}
			reply.Property = prop
		case req.Target == s.utf8 && (recipient == 0 || recipient == req.Requestor):
			if x.ChangePropertyChecked(c, x.PropModeReplace, req.Requestor, prop, s.utf8, 8, uint32(len(text)), text).Check() != nil {
				return []byte("unavailable")
			}
			reply.Property = prop
			recipient = req.Requestor
		}
		if x.SendEventChecked(c, false, req.Requestor, 0, string(reply.Bytes())).Check() != nil {
			return []byte("unavailable")
		}
		if req.Requestor == recipient {
			if timer == nil {
				timer = time.AfterFunc(quiet, release)
			} else {
				timer.Reset(quiet)
			}
		}
	}
}
