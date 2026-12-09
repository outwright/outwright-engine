// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/transport"
)

// lockedBuffer is a log file the daemon writes while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

// A password of distinctive bytes, added and then refused, is in no job broadcast, no line of
// the log and no answer or error.
func TestThePasswordIsInNoBroadcastLogOrError(t *testing.T) {
	const password = "Pw-7f3aé☃-distinctive"
	logged := &lockedBuffer{}
	smtp := smtpserver.Start(t, smtpserver.Options{})
	d := newDaemonOnFakes(t, true, func(cfg *transport.Config, env *mailtest.Env) {
		cfg.Log = slog.New(slog.NewJSONHandler(logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
		env.NoDAV()
	})
	watcher, err := client.Dial(context.Background(), d.home, client.NoStart(), client.WithBroadcasts())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = watcher.Close() })
	var mu sync.Mutex
	var heard [][]byte
	watcher.OnBroadcast(func(e protocol.Event) {
		b, _ := json.Marshal(e)
		mu.Lock()
		heard = append(heard, b)
		mu.Unlock()
	})

	// The fake takes only its own user and password: the distinctive one is refused.
	params := map[string]string{"email": "cy@example.org", "password": password, "sender_name": "Cy",
		"imap": fmt.Sprintf("%s:%d/plain-loopback", d.imap.Host(), d.imap.Port()),
		"smtp": fmt.Sprintf("%s:%d/plain-loopback", smtp.Host(), smtp.Port())}
	end := d.run(t, "accounts.add", params)
	if end.Type != protocol.TypeError || end.Code != protocol.CodeSignInNeeded {
		t.Fatalf("a refused password: %+v", end)
	}
	answers := [][]byte{}
	b, _ := json.Marshal(end)
	answers = append(answers, b)
	// And one the server takes: kept, and still never told.
	params["email"], params["password"] = imapserver.User, imapserver.Password
	if end := d.run(t, "accounts.add", params); end.Type != protocol.TypeResult {
		t.Fatalf("an add: %+v", end)
	}
	if n := len(d.alert.Calls()); n != 2 {
		t.Errorf("the owner was asked %d times", n)
	}
	// Both jobs' ends are heard before anything is searched.
	wait.Until(t, "both jobs heard ending", func() bool {
		mu.Lock()
		defer mu.Unlock()
		ended := 0
		for _, b := range heard {
			ended += bytes.Count(b, []byte(`"event":"ended"`))
		}
		return ended >= 2
	})

	mu.Lock()
	defer mu.Unlock()
	if len(heard) == 0 || len(logged.Bytes()) == 0 {
		t.Fatalf("%d broadcasts, %d bytes logged", len(heard), len(logged.Bytes()))
	}
	for _, text := range append(append(heard, answers...), logged.Bytes()) {
		if bytes.Contains(text, []byte(password)) || bytes.Contains(text, []byte("distinctive")) {
			t.Errorf("the password is in %s", text)
		}
	}
	for _, call := range d.alert.Calls() {
		if bytes.Contains([]byte(call.Text+fmt.Sprint(call.Report)), []byte("distinctive")) {
			t.Errorf("the password is in the question %+v", call)
		}
	}
}
