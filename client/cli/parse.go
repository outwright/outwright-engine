// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/client/dates"
	"github.com/outwright/outwright-engine/protocol"
)

// found is the command the leading words name: through its path or one of its aliases, how many
// words that took, and the params the alias fixes.
type found struct {
	cmd   *protocol.Command
	path  string
	words int
	fixed map[string]string
}

// find is the command whose cli_path or alias the leading words are, the longest that matches;
// its cmd is nil when none does.
func find(cat protocol.Catalog, args []string) found {
	var best found
	try := func(c *protocol.Command, path string, fixed map[string]string) {
		words := strings.Fields(path)
		if len(words) == 0 || len(words) <= best.words || len(words) > len(args) || !slices.Equal(words, args[:len(words)]) {
			return
		}
		best = found{cmd: c, path: path, words: len(words), fixed: fixed}
	}
	for i := range cat.Commands {
		c := &cat.Commands[i]
		try(c, c.CLIPath, nil)
		for _, a := range c.CLIAliases {
			try(forAlias(c, a), a.Path, a.Params)
		}
	}
	return best
}

// optionName is a param's option at the command line.
func optionName(p protocol.Param) string { return cmp.Or(p.CLIName, p.Name) }

// offName is the option that sets a bool param to no.
func offName(p protocol.Param) string { return cmp.Or(p.CLIOff, "no-"+optionName(p)) }

// boolWord is yes or no for a word a person writes after a bool option, and whether it is one.
func boolWord(w string) (string, bool) {
	switch strings.ToLower(w) {
	case "yes", "on", "true":
		return protocol.BoolYes, true
	case "no", "off", "false":
		return protocol.BoolNo, true
	}
	return "", false
}

// parse reads the command the leading words name and its options: --option value,
// --option=value, a bool's --option alone (yes), --option yes|no or its off option, and words
// without an option, which fill the positional params in order (the last of them takes every word
// left). A repeated option's values are joined with commas, a list of objects takes its option
// once per object, and an alias's params are fixed. An option the command does not offer, a missing
// value, a word with no place or a missing required param is a usage error. A secret is never
// taken from the arguments: parse answers the secrets to read from the input instead.
func parse(cat protocol.Catalog, args []string) (found, protocol.CommandRequest, []protocol.Param, error) {
	at := find(cat, args)
	if at.cmd == nil {
		return at, protocol.CommandRequest{}, nil, fmt.Errorf("no command %q; outwright help lists them", strings.Join(args, " "))
	}
	cmd, path := at.cmd, at.path
	options := map[string]protocol.Param{}
	offs := map[string]protocol.Param{}
	var positional []protocol.Param
	var settings []protocol.Param
	for _, p := range cmd.Params {
		if p.CLIHidden {
			continue
		}
		if p.CLISetting {
			// Taken as a setting word and its value, not as an option.
			settings = append(settings, p)
			continue
		}
		options[optionName(p)] = p
		if p.Kind == protocol.KindBool {
			offs[offName(p)] = p
			offs["no-"+optionName(p)] = p
		}
		if p.Positional > 0 {
			positional = append(positional, p)
		}
	}
	// The options of the commands this one routes to are taken too: one given sends it there.
	all := slices.Clone(cmd.Params)
	for _, target := range routeTargets(cat, cmd) {
		for _, p := range target.Params {
			if _, taken := options[optionName(p)]; taken || p.CLIHidden || p.Secret || p.Positional > 0 ||
				slices.ContainsFunc(all, func(q protocol.Param) bool { return q.Name == p.Name }) {
				continue
			}
			options[optionName(p)] = p
			all = append(all, p)
			if p.Kind == protocol.KindBool {
				offs[offName(p)] = p
				offs["no-"+optionName(p)] = p
			}
		}
	}
	slices.SortStableFunc(positional, func(a, b protocol.Param) int { return cmp.Compare(a.Positional, b.Positional) })
	params := map[string]string{}
	objectLists := map[string][]map[string]string{}
	var words []string
	rest := args[at.words:]
	// The setting word and what follows it are taken first: its value may look like an option.
	var settingWord string
	var settingValue []string
	if len(settings) > 0 {
		if i := settingAt(rest, options, positional); i >= 0 {
			settingWord, settingValue, rest = rest[i], rest[i+1:], rest[:i]
		}
	}
	for i := 0; i < len(rest); i++ {
		name, ok := strings.CutPrefix(rest[i], "--")
		if !ok {
			words = append(words, rest[i])
			continue
		}
		name, value, hasValue := strings.Cut(name, "=")
		if p, ok := offs[name]; ok && !hasValue {
			if p.Secret {
				return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s is asked for, never given here", path, name)
			}
			params[p.Name] = protocol.BoolNo
			continue
		}
		p, ok := options[name]
		switch {
		case !ok:
			return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: no option --%s", path, name)
		case p.Secret:
			return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s is asked for, never given here", path, name)
		}
		switch {
		case hasValue && p.Kind == protocol.KindBool:
			v, ok := boolWord(value)
			if !ok {
				return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s is yes or no", path, name)
			}
			value = v
		case hasValue:
		case p.Kind == protocol.KindBool:
			value = protocol.BoolYes
			if i+1 < len(rest) {
				if v, ok := boolWord(rest[i+1]); ok {
					i++
					value = v
				}
			}
		case i+1 < len(rest):
			i++
			value = rest[i]
		default:
			return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s needs a value", path, name)
		}
		if choice, ok := p.CLIChoices[value]; ok {
			value = choice
		}
		if slices.Contains(p.CLIOmit, value) {
			return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s takes %s", path, name, strings.Join(offered(p), ", "))
		}
		switch {
		case p.Kind == protocol.KindDate:
			// A day and its time may come as two words: --start friday 10:00.
			if i+1 < len(rest) && dates.IsClock(rest[i+1]) && len(strings.Fields(value)) == 1 && !dates.IsClock(value) {
				i++
				value += " " + rest[i]
			}
			resolved, err := dates.Parse(value, now())
			if err != nil {
				return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s: %v", path, name, err)
			}
			value = resolved
		case p.Kind == protocol.KindInt && p.Unit == protocol.UnitMinutes:
			minutes, err := parseMinutes(value)
			if err != nil {
				return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s: %v", path, name, err)
			}
			value = minutes
		}
		switch {
		case p.Kind == protocol.KindObjects:
			if err := addObject(p, value, objectLists); err != nil {
				return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s: %v", path, name, err)
			}
		case p.Repeat && params[p.Name] != "":
			params[p.Name] += "," + value
		default:
			params[p.Name] = value
		}
	}
	chosen := ""
	if len(settings) > 0 {
		var err error
		if chosen, err = takeSetting(at, settings, params, settingWord, settingValue); err != nil {
			return at, protocol.CommandRequest{}, nil, err
		}
	}
	if err := place(path, cmd.Params, positional, params, words); err != nil {
		return at, protocol.CommandRequest{}, nil, err
	}
	for name, list := range objectLists {
		b, err := json.Marshal(list)
		if err != nil {
			return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s: %v", path, name, err)
		}
		params[name] = string(b)
	}
	for name, value := range at.fixed {
		if _, given := params[name]; given {
			option := name
			for _, q := range cmd.Params {
				if q.Name == name {
					option = optionName(q)
				}
			}
			return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s is set by %s itself", path, option, path)
		}
		params[name] = value
	}
	for _, p := range all {
		// A file is read here and sent as its bytes: the daemon is never given a path.
		if file, set := params[p.Name]; set && p.Kind == protocol.KindData {
			data, err := readFile(file)
			if err != nil {
				return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: --%s: %v", path, optionName(p), err)
			}
			params[p.Name] = base64.StdEncoding.EncodeToString(data)
		}
	}
	// A number counted from 1 at the command line goes as the daemon counts it, from 0.
	for _, p := range cmd.Params {
		value, set := params[p.Name]
		if !set || p.CLIBase == 0 {
			continue
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < p.CLIBase {
			return at, protocol.CommandRequest{}, nil, fmt.Errorf("%s: %s counts from %d", path, optionName(p), p.CLIBase)
		}
		params[p.Name] = strconv.Itoa(n - p.CLIBase)
	}
	var secrets []protocol.Param
	for _, p := range cmd.Params {
		if p.Secret {
			// A setting's secret is asked for only when that is the setting being changed, and
			// then it is needed: an empty answer sends nothing.
			if p.CLISetting && p.Name == chosen {
				p.Required = true
			}
			if !p.CLISetting || p.Name == chosen {
				secrets = append(secrets, p)
			}
			continue
		}
		if _, set := params[p.Name]; p.Required && !set {
			return at, protocol.CommandRequest{}, nil, missing(at, p)
		}
	}
	return at, protocol.CommandRequest{Command: cmd.Name, Params: params}, secrets, nil
}

// literalFrom is where the words are taken literally: after the setting word of a command that
// changes settings (accounts set <account> <setting> ...), what follows is its value, even --json or
// --help. -1 when the words name no such command or no setting word.
func literalFrom(cat protocol.Catalog, args []string) int {
	var index []int
	var plain []string
	for i, a := range args {
		if a == "--json" {
			continue
		}
		plain = append(plain, a)
		index = append(index, i)
	}
	at := find(cat, plain)
	if at.cmd == nil {
		return -1
	}
	options := map[string]protocol.Param{}
	var positional []protocol.Param
	settings := false
	for _, p := range at.cmd.Params {
		switch {
		case p.CLIHidden:
		case p.CLISetting:
			settings = true
		default:
			options[optionName(p)] = p
			if p.Positional > 0 {
				positional = append(positional, p)
			}
		}
	}
	if !settings {
		return -1
	}
	i := settingAt(plain[at.words:], options, positional)
	if i < 0 {
		return -1
	}
	return index[at.words+i] + 1
}

// settingAt is where the setting word is among the words after the command's path: after the words
// the positional params take, skipping options and the values they take. -1 when there is none.
func settingAt(rest []string, options map[string]protocol.Param, positional []protocol.Param) int {
	open := len(positional)
	words := 0
	for i := 0; i < len(rest); i++ {
		if name, ok := strings.CutPrefix(rest[i], "--"); ok {
			name, _, hasValue := strings.Cut(name, "=")
			if p, known := options[name]; known && !hasValue && p.Kind != protocol.KindBool {
				i++
			}
			if p, known := options[name]; known && p.Positional > 0 {
				open--
			}
			continue
		}
		if words == open {
			return i
		}
		words++
	}
	return -1
}

// takeSetting is the setting the words named and its value: what follows the setting word, joined with
// spaces and whatever it looks like, which may be empty. A secret setting takes no value (it is asked
// for), and the name of the one chosen is answered. Nothing after the setting word is ever printed in
// an error: it may be a password.
func takeSetting(at found, settings []protocol.Param, params map[string]string, word string, value []string) (string, error) {
	names := make([]string, len(settings))
	for i, p := range settings {
		names[i] = optionName(p)
	}
	i := slices.IndexFunc(settings, func(p protocol.Param) bool { return optionName(p) == word })
	switch {
	case word == "":
		return "", fmt.Errorf("%s: the setting to change is missing. They are %s\n%s", at.path, strings.Join(names, ", "), usageLine(at))
	case i < 0:
		return "", fmt.Errorf("%s: that is no setting. They are %s", at.path, strings.Join(names, ", "))
	}
	p := settings[i]
	switch {
	case p.Secret && len(value) > 0:
		return "", fmt.Errorf("%s: the %s is asked for, never given here", at.path, optionName(p))
	case p.Secret:
	case len(value) == 0:
		return "", fmt.Errorf("%s: %s needs a value", at.path, optionName(p))
	default:
		params[p.Name] = strings.Join(value, " ")
	}
	return p.Name, nil
}

// place puts the words without an option into the positional params not given as options, in
// order: one word each, and every word left to the last, joined with commas for a list and spaces
// for text. Without positional params, a word fills the first required param not given, as before.
func place(path string, all, positional []protocol.Param, params map[string]string, words []string) error {
	if len(positional) == 0 {
		for _, w := range words {
			i := slices.IndexFunc(all, func(p protocol.Param) bool {
				_, set := params[p.Name]
				return p.Required && !p.Secret && !p.CLIHidden && !set
			})
			if i < 0 {
				return fmt.Errorf("%s: unexpected %q", path, w)
			}
			params[all[i].Name] = w
		}
		return nil
	}
	var open []protocol.Param
	for _, p := range positional {
		if _, set := params[p.Name]; !set {
			open = append(open, p)
		}
	}
	for i, p := range open {
		if len(words) == 0 {
			return nil
		}
		takesRest := i == len(open)-1 && (p.Kind == protocol.KindIDs || p.Repeat || p.Kind == protocol.KindString || p.Kind == protocol.KindQuery)
		if !takesRest {
			params[p.Name], words = words[0], words[1:]
			continue
		}
		sep := " "
		if p.Kind == protocol.KindIDs || p.Repeat {
			sep = ","
		}
		params[p.Name], words = strings.Join(words, sep), nil
	}
	if len(words) > 0 {
		return fmt.Errorf("%s: unexpected %q", path, words[0])
	}
	return nil
}

// command is the catalog's command named name, nil when there is none.
func command(cat protocol.Catalog, name string) *protocol.Command {
	for i := range cat.Commands {
		if cat.Commands[i].Name == name {
			return &cat.Commands[i]
		}
	}
	return nil
}

// routeTargets are the commands cmd routes to that the catalog has.
func routeTargets(cat protocol.Catalog, cmd *protocol.Command) []*protocol.Command {
	var out []*protocol.Command
	for _, r := range cmd.CLIRoutes {
		if t := command(cat, r.Command); t != nil {
			out = append(out, t)
		}
	}
	return out
}

// declares is whether cmd takes the param named name.
func declares(cmd *protocol.Command, name string) bool {
	return slices.ContainsFunc(cmd.Params, func(p protocol.Param) bool { return p.Name == name })
}

// sentTo is req for the command named target, with only the params it takes.
func sentTo(cat protocol.Catalog, req protocol.CommandRequest, target string) protocol.CommandRequest {
	t := command(cat, target)
	if t == nil {
		return req
	}
	params := map[string]string{}
	for name, value := range req.Params {
		if declares(t, name) {
			params[name] = value
		}
	}
	return protocol.CommandRequest{Command: t.Name, Params: params, Cursor: req.Cursor, ExpectOwner: req.ExpectOwner}
}

// routed is req sent where it belongs: to the command a route names when its param was given, or
// when a param only that command takes was; else as it is.
func routed(cat protocol.Catalog, cmd *protocol.Command, req protocol.CommandRequest) protocol.CommandRequest {
	for _, r := range cmd.CLIRoutes {
		if r.Given != "" && req.Params[r.Given] != "" {
			return sentTo(cat, req, r.Command)
		}
	}
	for name := range req.Params {
		if declares(cmd, name) {
			continue
		}
		for _, t := range routeTargets(cat, cmd) {
			if declares(t, name) {
				return sentTo(cat, req, t.Name)
			}
		}
	}
	return req
}

// rerouted is the command to run instead after cmd failed with code, by its routes; empty for none.
func rerouted(cmd *protocol.Command, code string) string {
	for _, r := range cmd.CLIRoutes {
		if r.OnCode != "" && r.OnCode == code {
			return r.Command
		}
	}
	return ""
}

// missing is the usage error for a required param not given: which it is, what to write for it
// (its help), and how the command is written.
func missing(at found, p protocol.Param) error {
	what := "--" + optionName(p)
	if p.Positional > 0 {
		what = wordName(p)
	}
	lines := []string{fmt.Sprintf("%s: %s is missing", at.path, what)}
	if p.Help != "" {
		lines[0] += ". " + sentence(p.Help)
	}
	lines = append(lines, usageLine(at))
	if p.Of == protocol.OfAccount {
		lines = append(lines, accountNote)
	}
	return errors.New(strings.Join(lines, "\n"))
}

// sentence is help text ending as a sentence does.
func sentence(s string) string {
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "?") || strings.HasSuffix(s, ")") {
		return s
	}
	return s + "."
}

// forAlias is the command as an alias sees it: the params of its own words, in order, the only
// words; the params it needs, needed.
func forAlias(c *protocol.Command, a protocol.CLIAlias) *protocol.Command {
	if len(a.Words) == 0 && len(a.Needs) == 0 {
		return c
	}
	own := *c
	own.Params = slices.Clone(c.Params)
	for i := range own.Params {
		if len(a.Words) > 0 {
			own.Params[i].Positional = slices.Index(a.Words, own.Params[i].Name) + 1
		}
		if slices.Contains(a.Needs, own.Params[i].Name) {
			own.Params[i].Required = true
		}
	}
	return &own
}
