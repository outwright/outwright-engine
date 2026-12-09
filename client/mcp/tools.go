// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/client/dates"
	"github.com/outwright/outwright-engine/protocol"
)

var classNote = map[protocol.Class]string{
	protocol.ClassSend:     " Sending asks the owner to confirm, unless they have set what agents may send.",
	protocol.ClassDelete:   " Deleting asks the owner to confirm, unless they have set what agents may delete.",
	protocol.ClassAccounts: " Always asks the owner to confirm.",
}

// sdkTool is a tool as MCP lists it.
func sdkTool(c Tool) *sdk.Tool {
	in := &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{}, AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}}}
	for _, p := range agentParams(c.Params) {
		in.Properties[p.Name] = paramSchema(p)
		if p.Required {
			in.Required = append(in.Required, p.Name)
		}
	}
	in.Properties["cursor"] = &jsonschema.Schema{Type: "string", Description: "The next of an earlier answer, for the page after it."}
	destructive := c.Destructive
	return &sdk.Tool{
		Name:        c.Name,
		Title:       c.Title,
		Description: strings.TrimSpace(c.Summary + classNote[c.Class]),
		InputSchema: in,
		OutputSchema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{
			"answer": {Type: "string", Description: "What was done, for a person."},
			"result": {Description: "The tool's result."},
			"next":   {Type: "string", Description: "Set while more remains: call again with cursor set to it."},
		}},
		Annotations: &sdk.ToolAnnotations{
			Title:           c.Title,
			ReadOnlyHint:    c.Class == protocol.ClassRead,
			DestructiveHint: &destructive,
			OpenWorldHint:   new(bool),
		},
	}
}

// agentParams are the params an agent may give: none that names an upload, which an agent never
// makes. A list's object that takes its bytes inline or as an upload then needs them inline.
func agentParams(params []protocol.Param) []protocol.Param {
	out := make([]protocol.Param, 0, len(params))
	for _, p := range params {
		if p.Kind == protocol.KindUpload {
			continue
		}
		if len(p.Fields) > 0 {
			hidden := slices.ContainsFunc(p.Fields, func(f protocol.Param) bool { return f.Kind == protocol.KindUpload })
			p.Fields = agentParams(p.Fields)
			for i, f := range p.Fields {
				if hidden && f.Kind == protocol.KindData {
					p.Fields[i].Required = true
				}
			}
		}
		out = append(out, p)
	}
	return out
}

func paramSchema(p protocol.Param) *jsonschema.Schema {
	s := &jsonschema.Schema{Type: "string"}
	switch p.Kind {
	case protocol.KindInt:
		s.Type = "integer"
	case protocol.KindBool:
		s.Type = "boolean"
	case protocol.KindIDs:
		s = &jsonschema.Schema{Type: "array", Items: &jsonschema.Schema{Type: "string"}}
	case protocol.KindDate:
		s.Description = "A day (today, tomorrow, friday, 2026-11-27) or a time (10:00, friday 10:00, 2026-11-27 10:00, 2026-11-27T10:00:00Z)."
	case protocol.KindQuery:
		s.Description = "A search in the language the server instructions describe."
	case protocol.KindData:
		s.Description = "The bytes in base64. Files are never named by path."
		s.ContentEncoding = "base64"
	case protocol.KindObjects:
		item := &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{},
			AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}}}
		for _, f := range p.Fields {
			item.Properties[f.Name] = paramSchema(f)
			if f.Required {
				item.Required = append(item.Required, f.Name)
			}
		}
		s = &jsonschema.Schema{Type: "array", Items: item}
	}
	if p.Secret {
		s.WriteOnly = true
		s.Description = "A secret: it goes to Outwright only and is never echoed back, logged or shown."
	}
	if p.Help != "" {
		help := p.Help
		if s.Description != "" && !strings.HasSuffix(help, ".") {
			help += "."
		}
		s.Description = strings.TrimSpace(help + " " + s.Description)
	}
	for _, c := range p.Choices {
		s.Enum = append(s.Enum, c)
	}
	if p.Default != "" {
		s.Default, _ = json.Marshal(defaultValue(p))
	}
	return s
}

func defaultValue(p protocol.Param) any {
	switch p.Kind {
	case protocol.KindBool:
		return p.Default == protocol.BoolYes
	case protocol.KindInt:
		if n, err := strconv.Atoi(p.Default); err == nil {
			return n
		}
	}
	return p.Default
}

// params turns a tool call's arguments into the protocol's strings: a bool as yes or no, a
// number in decimal, a list of ids joined by commas, a list of objects as JSON text. declared
// are the command's params, by name.
func params(raw json.RawMessage, declared map[string]protocol.Param) (map[string]string, string, error) {
	var args map[string]any
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return nil, "", fmt.Errorf("the arguments are not an object: %v", err)
		}
	}
	out := map[string]string{}
	cursor := ""
	for k, v := range args {
		if k == "cursor" {
			s, ok := v.(string)
			if !ok {
				return nil, "", fmt.Errorf("cursor is a string")
			}
			cursor = s
			continue
		}
		if _, ok := declared[k]; !ok {
			return nil, "", fmt.Errorf("%s is not something this tool takes", k)
		}
		if p := declared[k]; p.Kind == protocol.KindObjects {
			text, err := objects(p, v)
			if err != nil {
				return nil, "", err
			}
			out[k] = text
			continue
		}
		switch v := v.(type) {
		case string:
			if declared[k].Kind == protocol.KindDate {
				resolved, err := dates.Parse(v, time.Now())
				if err != nil {
					return nil, "", fmt.Errorf("%s: %v", k, err)
				}
				v = resolved
			}
			out[k] = v
		case bool:
			out[k] = map[bool]string{true: protocol.BoolYes, false: protocol.BoolNo}[v]
		case json.Number:
			out[k] = v.String()
		case []any:
			parts := make([]string, 0, len(v))
			for _, p := range v {
				s, ok := p.(string)
				if !ok {
					return nil, "", fmt.Errorf("%s is a list of strings", k)
				}
				parts = append(parts, s)
			}
			out[k] = strings.Join(parts, ",")
		case nil:
		default:
			return nil, "", fmt.Errorf("%s has a value of a kind no param takes", k)
		}
	}
	return out, cursor, nil
}

// objects is a list of objects as the protocol's JSON text, each holding only the param's fields,
// every one a string and the required ones given.
func objects(p protocol.Param, v any) (string, error) {
	list, ok := v.([]any)
	if !ok {
		return "", fmt.Errorf("%s is a list of objects", p.Name)
	}
	fields := map[string]protocol.Param{}
	for _, f := range p.Fields {
		fields[f.Name] = f
	}
	out := make([]map[string]string, 0, len(list))
	for i, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			return "", fmt.Errorf("%s %d is not an object", p.Name, i)
		}
		o := make(map[string]string, len(obj))
		for k, val := range obj {
			if _, known := fields[k]; !known {
				return "", fmt.Errorf("%s %d has no field %q", p.Name, i, k)
			}
			s, ok := val.(string)
			if !ok {
				return "", fmt.Errorf("%s %d: %s is a string", p.Name, i, k)
			}
			o[k] = s
		}
		for _, f := range p.Fields {
			if _, set := o[f.Name]; f.Required && !set {
				return "", fmt.Errorf("%s %d needs %s", p.Name, i, f.Name)
			}
		}
		out = append(out, o)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("%s: %v", p.Name, err)
	}
	return string(b), nil
}

// Tools are the tools Serve offers an agent for a daemon's catalog, as an MCP client lists them:
// by name, each as it reads back from the wire. Whether a tool is Offered is the daemon's to say
// when an agent connects, so every tool the catalog can serve is here.
func Tools(list protocol.Catalog) ([]*sdk.Tool, error) {
	cat := byName(list)
	var out []*sdk.Tool
	for _, t := range registered() {
		ft, ok := t.forCatalog(cat)
		if !ok {
			continue
		}
		b, err := json.Marshal(sdkTool(ft))
		if err != nil {
			return nil, err
		}
		var listed sdk.Tool
		if err := json.Unmarshal(b, &listed); err != nil {
			return nil, err
		}
		out = append(out, &listed)
	}
	slices.SortFunc(out, func(a, b *sdk.Tool) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
