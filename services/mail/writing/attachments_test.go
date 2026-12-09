// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
)

func bytesOf(n int) []byte { return bytes.Repeat([]byte{0x41}, n) }

func limited(b *box, limit int) Deps {
	d := b.deps()
	d.AttachmentLimit = limit
	return d
}

// AttachmentReaderTests.aFileWithinTheLimitIsReadWhole and anEmptyFileIsReadAsEmpty: what fits
// goes whole, an empty file among it.
func TestAnAttachmentWithinTheLimitGoesWhole(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	d, err := Compose(context.Background(), limited(b, 1_000), Request{Kind: KindNew, Attachments: []Attachment{
		{Name: "a.txt", Type: "text/plain", Data: bytesOf(1_000)}, {Name: "empty.bin", Data: nil}}})
	if err != nil {
		t.Fatal(err)
	}
	m := parsed(t, d)
	if len(m.Attachments) != 2 || !bytes.Equal(m.Attachments[0].Data, bytesOf(1_000)) || len(m.Attachments[1].Data) != 0 {
		t.Errorf("attachments %+v", m.Attachments)
	}
	if !d.HasAttachment {
		t.Errorf("the draft does not say it has attachments")
	}
}

// AttachmentReaderTests.aFileOverTheLimitIsTooLarge and noRoomLeftMakesAnyFileTooLarge, with
// ComposeModelTests.aFileIsAttachedOnlyWithinTheRoomLeft: the limit counts every attachment.
func TestAnAttachmentOverTheRoomLeftIsTooLarge(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	ctx := context.Background()
	for _, list := range [][]Attachment{
		{{Name: "a.bin", Data: bytesOf(1_001)}},
		{{Name: "a.bin", Data: bytesOf(990)}, {Name: "b.txt", Data: bytesOf(11)}},
	} {
		if _, err := Compose(ctx, limited(b, 1_000), Request{Kind: KindNew, Attachments: list}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%d attachments: %v", len(list), err)
		}
	}
	d, err := Compose(ctx, limited(b, 1_000), Request{Kind: KindNew, Attachments: []Attachment{
		{Name: "a.bin", Data: bytesOf(990)}, {Name: "b.txt", Data: bytesOf(10)}}})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range parsed(t, d).Attachments {
		names = append(names, a.Filename)
	}
	if !slices.Equal(names, []string{"a.bin", "b.txt"}) {
		t.Errorf("names %v", names)
	}
}

// The app's limit holds when none is given.
func TestTheLimitIsTheAppsByDefault(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	_, err := Compose(context.Background(), b.deps(), Request{Kind: KindNew, Attachments: []Attachment{{Name: "big", Data: make([]byte, MaxAttachmentBytes+1)}}})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err %v", err)
	}
}
