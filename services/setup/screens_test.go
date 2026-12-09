// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/platform/fake"
)

// The list says where and when the setup was made and which of its parts are left out (not in
// this build, or not readable), as the phone's preview shows them before the owner brings it here.
func TestTheListSaysWhereAndWhenTheSetupWasMadeAndWhatIsLeftOut(t *testing.T) {
	original := sender(t)
	b := exportBundle(t, original.exchange(futurePart{}, recordingPart{name: "broken", log: &orderLog{}}))
	asker := &scripted{}
	if _, err := newDevice(t).exchange(brokenPart{t: t}).Run(context.Background(), b, asker); err != nil {
		t.Fatal(err)
	}
	if len(asker.asked) == 0 || asker.asked[0].Kind != QuestionList {
		t.Fatalf("asked %+v", asker.asked)
	}
	list := asker.asked[0]
	if list.Device != "Test phone" || list.Created == "" {
		t.Errorf("made on %q at %q", list.Device, list.Created)
	}
	if !slices.Equal(list.NotInThisBuild, []string{"Future things"}) || !slices.Equal(list.Unreadable, []string{"Broken things"}) {
		t.Errorf("left out %q, unreadable %q", list.NotInThisBuild, list.Unreadable)
	}
}

// An account added that saves its contacts to the phone is reported so: the phone asks for
// Contacts and turns it off for those when refused.
func TestAnAccountSavingItsContactsToThePhoneIsReported(t *testing.T) {
	original := newDevice(t)
	saving, other := passwordAccount("pat@example.org"), passwordAccount("bo@example.org")
	saving.SavesContactsToPhone = true
	mustSave(t, original.store, saving)
	mustSave(t, original.store, other)
	b := exportBundle(t, original.exchange())
	r, err := newDevice(t).exchange().Run(context.Background(), b, &scripted{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.SavesContactsToPhone, []Item{accountItem("pat@example.org")}) {
		t.Errorf("saving to the phone %+v", r.SavesContactsToPhone)
	}
}

// steps records the steps a move tells.
type steps struct {
	mu   sync.Mutex
	seen []Step
}

func (s *steps) tell(step Step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, step)
}

func (s *steps) all() []Step {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

// A move tells its steps as it goes, for the owner's screen: the scanning side the device it
// looks for (by the name in the code), both sides when they are connected, and the sending side
// when the setup went.
func TestAMoveTellsItsSteps(t *testing.T) {
	nb := &fake.Neighbours{}
	shown, scanned := &steps{}, &steps{}
	receiving := Pairing{Exchange: newDevice(t).exchange(), Neighbours: nb, Options: loopback, Step: shown.tell}
	receiving.Exchange.Device = "New phone"
	sending := Pairing{Exchange: sender(t).exchange(), Neighbours: nb, Options: loopback, Step: scanned.tell}
	if _, _, rerr, serr := pairBoth(t, receiving, sending, false, &scripted{}, &scripted{}); rerr != nil || serr != nil {
		t.Fatal(rerr, serr)
	}
	if got := shown.all(); !slices.Equal(got, []Step{{Name: StepConnected}}) {
		t.Errorf("the showing side told %+v", got)
	}
	want := []Step{{Name: StepFinding, Device: "New phone"}, {Name: StepConnected}, {Name: StepSent}}
	if got := scanned.all(); !slices.Equal(got, want) {
		t.Errorf("the scanning side told %+v", got)
	}
}

// A device that connects, begins the handshake and never finishes it uses the code up, which is not
// the code running out unscanned: the owner is told a device came. (One that never speaks at all is
// passed over: TestAProbeBeforeTheScanLeavesTheCodeShown.)
func TestADeviceThatNeverShakesHandsSpendsTheCode(t *testing.T) {
	nb := &fake.Neighbours{}
	code := adapter.GeneratePairingCode(adapter.RoleReceives, "x")
	o := loopback
	o.Times.Handshake = 100 * time.Millisecond
	showing := show(context.Background(), nb, code, o)
	waitAdvertised(t, nb, code.Service)
	found, err := nb.Browse(context.Background(), code.Service)
	if err != nil {
		t.Fatal(err)
	}
	n := <-found
	silent, err := adapter.Dial(context.Background(), n.Host, n.Port, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	// The first octet of the handshake's length, and then nothing.
	if _, err := silent.Write([]byte{0x00}); err != nil {
		t.Fatal(err)
	}
	if r := <-showing; !errors.Is(r.err, ErrSpent) {
		t.Errorf("show: %v", r.err)
	}
}

// A code of a newer version is told apart from text that is no code: the owner updates first.
func TestACodeOfANewerVersionIsToldApart(t *testing.T) {
	p := Pairing{Exchange: newDevice(t).exchange(), Neighbours: &fake.Neighbours{}, Options: loopback}
	newer := adapter.GeneratePairingCode(adapter.RoleReceives, "Other")
	newer.Version = adapter.PairingCodeVersion + 1
	if _, err := p.Pair(context.Background(), newer.Text(), true, nil, &scripted{}); !errors.Is(err, ErrNewerCode) {
		t.Errorf("newer: %v", err)
	}
}
