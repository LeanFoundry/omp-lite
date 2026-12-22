package browser

import (
	"context"
	"encoding/json"
	"fmt"
)

// Dialog is a JavaScript confirm or prompt waiting for an answer. The page's
// script is stopped until it gets one.
type Dialog struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (d *Dialog) String() string {
	message, _ := truncateUTF8(d.Message, 200)
	return fmt.Sprintf("a %s dialog %q", d.Type, message)
}

const answerDialogHint = `answer it with op dialog and accept true or false (text answers a prompt)`

// watchDialogs records the dialogs of an attached page session.
func (c *Client) watchDialogs(sessionID string) {
	c.sessionsMu.Lock()
	c.dialogs[sessionID] = nil
	c.sessionsMu.Unlock()
}

// pendingDialog is the confirm or prompt the session is stopped in, or nil.
func (c *Client) pendingDialog(sessionID string) *Dialog {
	c.sessionsMu.RLock()
	defer c.sessionsMu.RUnlock()
	return c.dialogs[sessionID]
}

func (c *Client) setDialog(sessionID string, dialog *Dialog) {
	c.sessionsMu.Lock()
	if _, watched := c.dialogs[sessionID]; watched {
		c.dialogs[sessionID] = dialog
	}
	c.sessionsMu.Unlock()
}

// dialogAnswered forgets dialog, unless the page has already opened another.
func (c *Client) dialogAnswered(sessionID string, dialog *Dialog) {
	c.sessionsMu.Lock()
	if current, watched := c.dialogs[sessionID]; watched && current == dialog {
		c.dialogs[sessionID] = nil
	}
	c.sessionsMu.Unlock()
}

// trackDialog follows dialog events. As in omp, alert and beforeunload are
// accepted at once and confirm and prompt wait for the caller.
func (c *Client) trackDialog(ev Event) {
	switch ev.Method {
	case "Page.javascriptDialogClosed":
		c.setDialog(ev.SessionID, nil)
	case "Page.javascriptDialogOpening":
		var dialog Dialog
		if json.Unmarshal(ev.Params, &dialog) != nil {
			return
		}
		c.sessionsMu.RLock()
		_, watched := c.dialogs[ev.SessionID]
		c.sessionsMu.RUnlock()
		if !watched {
			return
		}
		if dialog.Type == "alert" || dialog.Type == "beforeunload" {
			// Off the dispatch goroutine, which must not wait for a reply.
			go func() {
				_, _ = c.call(context.Background(), ev.SessionID, "Page.handleJavaScriptDialog", map[string]any{"accept": true}, 0)
			}()
			return
		}
		c.setDialog(ev.SessionID, &dialog)
	}
}
