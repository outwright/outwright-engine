// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

// Class is a command's one permission class. It never depends on the parameters or on state.
type Class string

// The permission classes.
const (
	ClassRead     Class = "read"
	ClassChange   Class = "change"
	ClassSend     Class = "send"
	ClassDelete   Class = "delete"
	ClassAccounts Class = "accounts"
)

// The param kinds. A bool is sent as BoolYes or BoolNo.
const (
	KindString = "string"
	KindInt    = "int"
	KindBool   = "bool"
	KindID     = "id"
	KindIDs    = "ids"
	KindDate   = "date"
	KindQuery  = "query"
	// KindObjects is a list of objects whose fields are the param's Fields, sent as JSON text:
	// [{"name": "a.pdf", "data": "…"}], every field's value a string.
	KindObjects = "objects"
	// KindData is a field's bytes in base64 (standard encoding, padded).
	KindData = "data"
	// KindUpload is an upload transfer.upload holds, by the id it answered: a file too large to
	// go inline. An agent never uploads, so the MCP shim offers no such param.
	KindUpload = "upload"

	BoolYes = "yes"
	BoolNo  = "no"
)

// Param is one parameter a command declares.
type Param struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	Required bool     `json:"required"`
	Default  string   `json:"default,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	// Secret is a value such as a password: the daemon never logs it, never puts it in a job's
	// broadcast or an error, and the CLI reads it from the terminal without echo, never from its
	// arguments.
	Secret bool `json:"secret,omitempty"`
	// CLISetting is a param the command line takes as a setting word and its value, outwright <path>
	// <words> <setting> <value>, the word being its CLIName (else its name), and never as an option;
	// a secret one is asked for apart. A command's CLISetting params are the settings it changes.
	CLISetting bool `json:"cli_setting,omitempty"`
	// Fields are the fields of each object of a KindObjects param.
	Fields []Param `json:"fields,omitempty"`
	// Grammar is a KindQuery param's search language in one paragraph, for whoever writes one.
	Grammar string `json:"grammar,omitempty"`
	// Help is one line for a person: what the value is, with an example.
	Help string `json:"help,omitempty"`

	// How the command line presents the param; every other client ignores these.

	// CLIName is the option's name at the command line, when it is not Name.
	CLIName string `json:"cli_name,omitempty"`
	// CLIOff is the option that sets a bool to no; "no-" and the option's name when empty.
	CLIOff string `json:"cli_off,omitempty"`
	// Positional is the place, from 1, of the words without an option that fill the param; 0
	// for none. A KindIDs or Repeat param takes every word left.
	Positional int `json:"positional,omitempty"`
	// Repeat is a param the command line takes more than once, its values joined with commas.
	Repeat bool `json:"repeat,omitempty"`
	// Of is what an id names (OfAccount, OfFolder, OfCalendar, OfBook): the command line takes
	// its name, or an account's address, as well as the id.
	Of string `json:"of,omitempty"`
	// Unit is what a KindInt counts, UnitMinutes for a length of time: the command line takes
	// 15m, 1h or 2d for it.
	Unit string `json:"unit,omitempty"`
	// Twice is a secret being chosen (a new passphrase): the command line asks for it twice and
	// takes it only when both match.
	Twice bool `json:"twice,omitempty"`
	// CLIHidden is a param the command line does not offer: an app's own.
	CLIHidden bool `json:"cli_hidden,omitempty"`
	// CLIChoices are the command line's words for some of Choices: word to choice.
	CLIChoices map[string]string `json:"cli_choices,omitempty"`
	// CLIOmit are choices the command line neither offers nor takes: an app's own (what its
	// screen shows).
	CLIOmit []string `json:"cli_omit,omitempty"`
	// CLIBase is what a KindInt counts from at the command line, when not from 0: an attachment's
	// number from 1, as a person counts.
	CLIBase int `json:"cli_base,omitempty"`
}

// UnitMinutes is a Param.Unit: a length of time in minutes.
const UnitMinutes = "minutes"

// What a param's id names, for Param.Of.
const (
	OfAccount  = "account"
	OfFolder   = "folder"
	OfCalendar = "calendar"
	OfBook     = "book"
	// OfContact and OfEvent are named by what a person calls them: a contact by its name or an
	// address, an event by its title, or its title and day.
	OfContact = "contact"
	OfEvent   = "event"
)

// CLIAlias is one more command-line path for a command, with params it fixes, and what it does
// when that is not the command's own summary (reply: reply to a message).
type CLIAlias struct {
	Path    string            `json:"path"`
	Params  map[string]string `json:"params,omitempty"`
	Summary string            `json:"summary,omitempty"`
	// Words are the params this path takes as words without an option, in order, in place of the
	// command's own (forget <address> <fingerprint> beside delete <account>).
	Words []string `json:"words,omitempty"`
	// Needs are the params this path needs given (reply's message), beside the command's own.
	Needs []string `json:"needs,omitempty"`
}

// CLIRoute is another command the command line runs in a command's place: when Given names a
// param that was given, or when the command failed with OnCode (and so changed nothing). The
// other command takes the same params.
type CLIRoute struct {
	Given   string `json:"given,omitempty"`
	OnCode  string `json:"on_code,omitempty"`
	Command string `json:"command"`
}

// Command is one entry of the catalog.
type Command struct {
	Name      string  `json:"name"`
	CLIPath   string  `json:"cli_path,omitempty"`
	Title     string  `json:"title"`
	Group     string  `json:"group"`
	Summary   string  `json:"summary,omitempty"`
	Class     Class   `json:"class"`
	Read      bool    `json:"read"`
	Available bool    `json:"available"`
	Params    []Param `json:"params,omitempty"`
	// Destructive is a command that removes the owner's data (a message, an event, an account),
	// whatever its class: every delete, and a send or change that deletes too. Omitted when false.
	Destructive bool `json:"destructive,omitempty"`
	// Trusted names the answer's fields that are ours (ids, dates, codes, outcomes, kinds), at any
	// depth: a client that hands an answer to a model frames every other string in it as text
	// someone else wrote, so a field not named, one added later too, is framed.
	Trusted []string `json:"trusted"`
	// NotForAgents is a command for the owner alone: the MCP shim never offers it to an agent, and
	// the daemon refuses it (refused) on every connection but the owner's own and a verified
	// Outwright app's, unless CLI says the CLI runs it too. Omitted when false.
	NotForAgents bool `json:"not_for_agents,omitempty"`
	// CLI is a NotForAgents command the CLI runs too, so on any connection, where something other
	// than the connection stands on it: the gate's ask that says the asker gets every secret
	// (setup.export, setup.send), or the secret id of a transfer only its own client was handed
	// (transfer.download, transfer.upload). Omitted when false.
	CLI bool `json:"cli,omitempty"`
	// CLICommon is a command a person uses every day: the command line names it for its group
	// when outwright is run alone. Omitted when false.
	CLICommon bool `json:"cli_common,omitempty"`
	// CLIAliases are more command-line paths for the command, each fixing some params.
	CLIAliases []CLIAlias `json:"cli_aliases,omitempty"`
	// CLIRoutes are the commands the command line runs in this one's place, the first that applies.
	CLIRoutes []CLIRoute `json:"cli_routes,omitempty"`
	// CLIFile is, for a command whose answer carries a file, where: the command line saves it.
	CLIFile *CLIFile `json:"cli_file,omitempty"`
}

// UntrustedFields is the key of an object's list of its own fields that are someone else's text
// although the command trusts fields of that name (a subscribed calendar's name its feed gave): a
// client that hands the answer to a model frames them as it frames every field not trusted.
const UntrustedFields = "untrusted"

// CLIFile says which field of a command's answer holds a file's bytes in base64, and the name the
// command line saves it under when no --out is given (the day put before its extension).
type CLIFile struct {
	Field string `json:"field"`
	Name  string `json:"name"`
}

// Catalog is the payload of the commands command: the menu, and every name.
type Catalog struct {
	Commands []Command `json:"commands"`
	Names    []string  `json:"names"`
}

// The reserved names. No command is named with the ControlPrefix.
const (
	CommandCatalog = "commands"
	ControlPrefix  = "daemon."
	ControlJobs    = "daemon.jobs"
	ControlAttach  = "daemon.attach"
	ControlCancel  = "daemon.cancel"
	ControlLeave   = "daemon.leave"
	// ControlStop stops the daemon: refused while a job runs or waits on the owner, unless
	// force (now) or when_done (once the last one ends; new commands meanwhile are stopping).
	ControlStop = "daemon.stop"
)

// ClientMCP is the name `outwright mcp` gives itself in the handshake (clientInfo): what it sends
// is an agent's, which chooses the default signature and nothing else.
const ClientMCP = "outwright-mcp"

// WallTime is a date param's form for a clock time with no offset: the wall clock it names, read
// in the zone the command reads it in (the event's, else the daemon's).
const WallTime = "2006-01-02T15:04:05"
