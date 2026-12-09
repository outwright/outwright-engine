// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/protocol"
)

// maxFileBytes is the most of a file the CLI reads to send; the daemon holds a message to a
// smaller limit of its own.
const maxFileBytes = 64 << 20

// fileKey is the key that names a local file, which the CLI reads itself: the daemon is never
// given a path, only the bytes.
const fileKey = "file"

// addObject reads one object of a list param and adds it to lists. The value is either a file's
// path, or the object's fields as name=value pairs separated by commas, where file=<path> is a
// file. A file's bytes go into the object's data field in base64, its base name into name and its
// type, by its extension, into type, unless those are given.
func addObject(p protocol.Param, value string, lists map[string][]map[string]string) error {
	fields := map[string]protocol.Param{}
	dataField := ""
	for _, f := range p.Fields {
		fields[f.Name] = f
		if f.Kind == protocol.KindData && dataField == "" {
			dataField = f.Name
		}
	}
	obj := map[string]string{}
	path := ""
	if !strings.Contains(value, "=") {
		path = value
	} else {
		for _, pair := range strings.Split(value, ",") {
			k, v, ok := strings.Cut(pair, "=")
			_, known := fields[k]
			switch {
			case !ok:
				return fmt.Errorf("%q is no name=value", pair)
			case k == fileKey && dataField != "":
				path = v
			case !known:
				return fmt.Errorf("an object has no field %q", k)
			default:
				obj[k] = v
			}
		}
	}
	if path != "" {
		data, err := readFile(path)
		if err != nil {
			return err
		}
		obj[dataField] = base64.StdEncoding.EncodeToString(data)
		if _, declared := fields["name"]; declared && obj["name"] == "" {
			obj["name"] = filepath.Base(path)
		}
		if _, declared := fields["type"]; declared && obj["type"] == "" {
			if t := mime.TypeByExtension(filepath.Ext(path)); t != "" {
				obj["type"] = t
			}
		}
	}
	for _, f := range p.Fields {
		if _, set := obj[f.Name]; f.Required && !set {
			return fmt.Errorf("an object needs %s", f.Name)
		}
	}
	lists[p.Name] = append(lists[p.Name], obj)
	return nil
}

// readFile is a file's bytes, refused past maxFileBytes.
func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the file can't be read: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("the file can't be read: %w", err)
	case len(data) > maxFileBytes:
		return nil, errors.New("the file is larger than a message takes")
	}
	return data, nil
}

// uploadLarge sends the files of a list param in pieces (transfer.upload) when together they are
// over what a command takes inline, each object then naming its upload instead of carrying its
// bytes. A command whose objects take no upload is left as it is.
func uploadLarge(ctx context.Context, conn Conn, cat protocol.Catalog, req *protocol.CommandRequest) error {
	i := slices.IndexFunc(cat.Commands, func(c protocol.Command) bool { return c.Name == req.Command })
	if i < 0 {
		return nil
	}
	for _, p := range cat.Commands[i].Params {
		dataField, uploadField := "", ""
		for _, f := range p.Fields {
			switch {
			case f.Kind == protocol.KindData && dataField == "":
				dataField = f.Name
			case f.Kind == protocol.KindUpload && uploadField == "":
				uploadField = f.Name
			}
		}
		text := req.Params[p.Name]
		if p.Kind != protocol.KindObjects || dataField == "" || uploadField == "" || text == "" {
			continue
		}
		var list []map[string]string
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			return fmt.Errorf("--%s: %v", p.Name, err)
		}
		total := 0
		for _, obj := range list {
			total += base64.StdEncoding.DecodedLen(len(obj[dataField]))
		}
		if total <= protocol.InlineMax {
			continue
		}
		for _, obj := range list {
			encoded, set := obj[dataField]
			if !set {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return fmt.Errorf("--%s: %v", p.Name, err)
			}
			token, err := uploadFile(ctx, conn, data)
			if err != nil {
				return fmt.Errorf("--%s: %w", p.Name, err)
			}
			obj[uploadField] = token
			delete(obj, dataField)
		}
		b, err := json.Marshal(list)
		if err != nil {
			return fmt.Errorf("--%s: %v", p.Name, err)
		}
		req.Params[p.Name] = string(b)
	}
	return nil
}
