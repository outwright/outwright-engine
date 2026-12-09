// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	pushsvc "github.com/outwright/outwright-engine/services/push"
)

// maxRegistry is the largest handed registry read: the Swift engine's file was at most 1 MiB, its
// secrets a few hundred octets an account more.
const maxRegistry = 4 << 20

// importRegistrySpec is push.import_registry: the phone's handover hands the Swift engine's push
// registry over, whole in data or by transfer.upload.
func (d Deps) importRegistrySpec(spec func(string, string, string, protocol.Class, commands.Handler, ...protocol.Param) commands.Spec) commands.Spec {
	s := spec("push.import_registry", "Bring the push registry over",
		"The phone's handover: the Swift engine's push registry (the device, the registrations and their secrets, the addresses issued and dropped), kept so push goes on.",
		protocol.ClassChange, d.importRegistry,
		protocol.Param{Name: "data", Kind: protocol.KindData},
		protocol.Param{Name: "upload", Kind: protocol.KindUpload, Secret: true})
	// The upload is taken as the job starts, so it goes from the daemon's hold however the job ends;
	// off the owner's own connection it is not touched.
	s.Prepare = func(_ context.Context, req commands.Request) (any, error) {
		if !req.Owner {
			return nil, errNotTheOwners
		}
		return d.handed(req.Params)
	}
	s.Command.Trusted = []string{"registrations", "issued", "skipped"}
	return s
}

// handed is the registry the params carry: data, or an upload. Both or neither, data not in
// base64, or JSON that is not a registry is resolve_failed.
func (d Deps) handed(params map[string]string) (pushsvc.Handed, error) {
	data, token := params["data"], params["upload"]
	if (data == "") == (token == "") {
		return pushsvc.Handed{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "give the registry, whole or as an upload", Param: "data"}
	}
	var raw []byte
	if token != "" {
		if d.Transfers == nil {
			return pushsvc.Handed{}, commands.Fail(protocol.CodeResolveFailed, "no upload %q", token)
		}
		var err error
		if raw, err = d.Transfers.Take(token); err != nil {
			return pushsvc.Handed{}, err
		}
	} else {
		if base64.StdEncoding.DecodedLen(len(data)) > protocol.TransferChunk+2 {
			return pushsvc.Handed{}, commands.Fail(protocol.CodeTooLarge, "a registry over %d KB is sent in pieces first", protocol.TransferChunk/1000)
		}
		var err error
		if raw, err = base64.StdEncoding.DecodeString(data); err != nil {
			return pushsvc.Handed{}, commands.Fail(protocol.CodeResolveFailed, "the registry can't be read")
		}
	}
	if len(raw) > maxRegistry {
		return pushsvc.Handed{}, commands.Fail(protocol.CodeTooLarge, "the registry is larger than one can be")
	}
	var h pushsvc.Handed
	if err := json.Unmarshal(raw, &h); err != nil {
		return pushsvc.Handed{}, commands.Fail(protocol.CodeResolveFailed, "not a push registry")
	}
	return h, nil
}

func (d Deps) importRegistry(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	h, prepared := req.Prepared.(pushsvc.Handed)
	if !prepared {
		var err error
		if h, err = d.handed(req.Params); err != nil {
			return commands.Result{}, err
		}
	}
	var held []model.Account
	if d.Accounts != nil {
		var err error
		if held, err = d.Accounts.Accounts(ctx); err != nil {
			return commands.Result{}, err
		}
	}
	imported, err := d.Push.ImportRegistry(ctx, h, held)
	if err != nil {
		return commands.Result{}, failed(err)
	}
	return commands.Result{Payload: imported,
		Answer: fmt.Sprintf("Kept %d push registrations and %d addresses.", imported.Registrations, imported.Issued)}, nil
}
