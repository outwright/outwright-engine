// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package managesieve

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/sieveserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

const user = "jk@example.org"

func start(t *testing.T, o sieveserver.Options) *sieveserver.Server {
	t.Helper()
	if o.Users == nil {
		o.Users = map[string]string{user: "secret"}
	}
	return sieveserver.Start(t, o)
}

func connect(t *testing.T, s *sieveserver.Server) (*Client, error) {
	t.Helper()
	ctx := wait.Context(t)
	e := lineconn.Endpoint{Host: "127.0.0.1", Port: s.Port(), Security: lineconn.StartTLS}
	c, err := Connect(ctx, e, lineconn.Options{RootCAs: s.RootCAs(), Timeout: wait.Limit})
	if c != nil {
		t.Cleanup(func() { _ = c.Logout(context.Background()) })
	}
	return c, err
}

func signedIn(t *testing.T, s *sieveserver.Server) *Client {
	t.Helper()
	c, err := connect(t, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AuthenticatePlain(context.Background(), user, model.NewSecret("secret")); err != nil {
		t.Fatal(err)
	}
	return c
}
