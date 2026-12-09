// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth_test

import (
	"context"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/model"
)

// The scopes a token was granted are its answer's scope (RFC 6749 section 5.1); an answer that
// names none was granted what was asked for.
func TestTokenAnswerScopesAreRead(t *testing.T) {
	s, c := withServer(t)
	s.Script(
		httpserver.JSON(200, `{"access_token":"a","token_type":"Bearer","expires_in":60,"scope":"Mail.ReadWrite  User.Read"}`),
		httpserver.JSON(200, `{"access_token":"a","token_type":"Bearer","expires_in":60}`),
		httpserver.JSON(200, `{"access_token":"a","token_type":"Bearer","expires_in":60,"scope":["not","text"]}`),
	)
	ctx := context.Background()
	r := model.NewSecret("r")
	for i, want := range [][]string{{"Mail.ReadWrite", "User.Read"}, graphScopes, graphScopes} {
		tokens, err := c.Refresh(ctx, r, graphScopes)
		if err != nil {
			t.Fatalf("answer %d: %v", i, err)
		}
		if !slices.Equal(tokens.Scopes, want) {
			t.Errorf("answer %d: scopes %q", i, tokens.Scopes)
		}
	}
}
