// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/protocol"
)

// Initialize is the handshake: the daemon's build and plan, whether the connection is the owner's,
// and the one place a client opts in to broadcasts.
func (c *conn) Initialize(_ context.Context, req acp.InitializeRequest) (acp.InitializeResponse, error) {
	if req.ClientInfo != nil {
		c.clientName = clientName(req.ClientInfo.Name)
	}
	if list, ok := req.Meta[protocol.MetaWithout].([]any); ok {
		for _, t := range list {
			switch t {
			case protocol.TypeJob:
				c.withoutJob.Store(true)
			case protocol.TypeLogs:
				c.withoutLogs.Store(true)
			}
		}
	}
	if on, _ := req.Meta[protocol.MetaBroadcasts].(bool); on {
		c.s.subscribe(c)
		if c.ownersApp() && c.s.cfg.AppListening != nil {
			c.s.cfg.AppListening()
		}
	}
	// Each handshake answered is logged: an engine opened whose first answer never came shows (#301).
	c.s.log.Info("initialize", "client", c.clientName, "owner", c.ownersApp())
	return acp.InitializeResponse{
		ProtocolVersion: acp.ProtocolVersionNumber,
		AgentInfo:       &acp.Implementation{Name: protocol.DaemonName, Version: c.s.cfg.Version},
		AuthMethods:     []acp.AuthMethod{},
		Meta:            map[string]any{protocol.MetaPlan: c.s.cfg.Plan, protocol.MetaOwner: c.ownersApp()},
	}, nil
}

// maxClientName is the most of a client's name kept.
const maxClientName = 64

// clientName is the name a client gave, its control characters dropped and cut to
// maxClientName bytes on a character's edge.
func clientName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	for len(name) > maxClientName {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name
}

// NewSession mints a session: a client takes one per command.
func (c *conn) NewSession(context.Context, acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: acp.SessionId(newID())}, nil
}

// Cancel is ACP's cancel of a prompt: the command running on the session ends, a read or a job,
// and one whose prompt has not started yet ends as it starts. (The SDK ends a prompt's context
// too, but only once the prompt has registered, which a cancel sent at once can overtake.)
func (c *conn) Cancel(_ context.Context, n acp.CancelNotification) error {
	c.cancelSession(n.SessionId)
	return nil
}

func (c *conn) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, acp.NewMethodNotFound("authenticate")
}

func (c *conn) Logout(context.Context, acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, acp.NewMethodNotFound("logout")
}

func (c *conn) CloseSession(context.Context, acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, nil
}

func (c *conn) ListSessions(context.Context, acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, acp.NewMethodNotFound("session/list")
}

func (c *conn) ResumeSession(context.Context, acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, acp.NewMethodNotFound("session/resume")
}

func (c *conn) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, acp.NewMethodNotFound("session/set_config_option")
}

func (c *conn) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, acp.NewMethodNotFound("session/set_mode")
}
