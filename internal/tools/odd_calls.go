package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
)

// otherNames are what other agents call the arguments of their file tools, and ours. Models
// that were trained on those send them by habit.
var otherNames = map[string]string{"file_path": "path", "old_string": "old_text", "new_string": "new_text"}

// inOurNames is args with the names that the file tools use. It goes before everything that
// looks at a call, so that a hook judges the path that is written to.
func inOurNames(tool string, args json.RawMessage) json.RawMessage {
	switch tool {
	case "read_file", "edit_file", "write_file", notebookEditName, deleteFileName:
	default:
		return args
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil {
		return args
	}
	renamed := false
	for theirs, ours := range otherNames {
		if value, sent := fields[theirs]; sent && fields[ours] == nil {
			fields[ours], renamed = value, true
			delete(fields, theirs)
		}
	}
	var edits []json.RawMessage
	if json.Unmarshal(fields["edits"], &edits) == nil && tool == "edit_file" {
		for i, e := range edits {
			edits[i] = inOurNames(tool, e)
			renamed = renamed || !bytes.Equal(edits[i], e)
		}
		fields["edits"], _ = json.Marshal(edits) // what was read as JSON has no error
	}
	if !renamed {
		return args
	}
	args, _ = json.Marshal(fields)
	return args
}

// inOurTypes is args with "20" as 20, "true" as true and "[...]" as the list that it holds,
// for each argument of T that is no text, and a lone object as a list of one.
func inOurTypes[T any](args json.RawMessage) json.RawMessage {
	for {
		wrong, ok := errors.AsType[*json.UnmarshalTypeError](json.Unmarshal(args, new(T)))
		if !ok {
			return args
		}
		name := wrong.Field[strings.LastIndexByte(wrong.Field, '.')+1:]
		var fields map[string]json.RawMessage
		if json.Unmarshal(args, &fields) != nil {
			return args
		}
		var text string
		switch value := fields[name]; {
		case json.Unmarshal(value, &text) == nil && text != "" && json.Valid([]byte(text)):
			fields[name] = json.RawMessage(text)
		case wrong.Value == "object" && wrong.Type.Kind() == reflect.Slice && len(value) > 0 && value[0] == '{':
			fields[name] = json.RawMessage("[" + string(value) + "]")
		default:
			return args
		}
		args, _ = json.Marshal(fields)
	}
}
