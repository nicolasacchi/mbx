package commands

// Rows of the list commands. Metabase sends every field of every card or table,
// megabytes for one list, so a list prints a few fields of each row unless
// --full asks for the rest.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/output"
)

var (
	listFullFlag bool
	listRowsFlag int
)

// shortFields are the fields of a short row, in print order. A nested object
// keeps its shape, with its id and name only. Fields that the server did not
// send are left out.
var shortFields = map[string][]string{
	"cards.list":       {"id", "name", "collection_id", "collection", "database_id", "type", "display", "archived", "last_query_start", "last_used_at", "updated_at"},
	"tables.list":      {"id", "schema", "name", "db_id", "description"},
	"collections.list": {"id", "name", "location", "parent_id", "archived", "is_personal"},
	"dashboards.list":  {"id", "name", "collection_id", "archived", "updated_at", "last_viewed_at"},
}

func addListFlags(cmds ...*cobra.Command) {
	for _, cmd := range cmds {
		cmd.Flags().BoolVar(&listFullFlag, "full", false, "Print every field of every row, as Metabase sends it")
		cmd.Flags().IntVar(&listRowsFlag, "rows", 0, "Print at most this many rows (0 = no limit; default 100 under an agent, without --full)")
		cmd.Long = cmd.Short + `.

Each row has a few fields (id, name, where it is, dates); --full prints all of
them. --jq filters all fields of all rows; whole rows in its result are printed
short, and the row limit applies to it.`
	}
}

// printList prints the rows of a list command.
func printList(cmd *cobra.Command, command string, rows []byte) error {
	if listRowsFlag < 0 {
		return &validationError{msg: fmt.Sprintf("invalid --rows %d: use 0 for no limit", listRowsFlag)}
	}
	printed := rows
	if jqFlag != "" {
		filtered, err := output.ApplyFilter(rows, jqFlag)
		if err != nil {
			return err
		}
		printed = filtered
	}
	if !listFullFlag && holdsWholeRows(printed, rows) {
		short, omitted := shortRows(printed, shortFields[command])
		printed = short
		table := !jsonFlag && jqFlag == "" && !compactFlag && !agentMode() && output.IsTTY()
		if len(omitted) > 0 && !table {
			fmt.Fprintf(os.Stderr, "note: fields left out of the rows: %s; --full prints them\n", strings.Join(omitted, ", "))
		}
	}
	rows = printed
	limit := listRowsFlag
	if !cmd.Flags().Changed("rows") && !listFullFlag && agentMode() {
		limit = agentDefaultRows
	}
	if all := gjson.ParseBytes(rows); limit > 0 && all.IsArray() {
		if list := all.Array(); len(list) > limit {
			raw := make([]string, limit)
			for i := range raw {
				raw[i] = list[i].Raw
			}
			rows = []byte("[" + strings.Join(raw, ",") + "]")
			fmt.Fprintf(os.Stderr, "warning: only the first %d of %d rows are shown; --rows 0 prints all, or choose with --jq\n", limit, len(list))
		}
	}
	return output.PrintData(command, rows, jsonFlag || jqFlag != "", "")
}

// holdsWholeRows reports whether data is one of the rows, or an array of them.
// Values that a filter took out of the rows are printed as they are.
func holdsWholeRows(data, rows []byte) bool {
	all, values := gjson.ParseBytes(rows), gjson.ParseBytes(data).Array() // of one object: the object
	if !all.IsArray() || len(values) == 0 {
		return false
	}
	known := map[string]bool{}
	for _, row := range all.Array() {
		known[row.Raw] = true
	}
	for _, v := range values {
		if !v.IsObject() || !known[v.Raw] {
			return false
		}
	}
	return true
}

// shortRows reduces a row, or each row of an array, to fields and returns the
// names of the others.
func shortRows(rows []byte, fields []string) (short []byte, omitted []string) {
	left := map[string]bool{}
	var out bytes.Buffer
	list := gjson.ParseBytes(rows)
	if list.IsArray() {
		out.WriteByte('[')
		for i, row := range list.Array() {
			if i > 0 {
				out.WriteByte(',')
			}
			writeFields(&out, row.Map(), fields, "", left)
		}
		out.WriteByte(']')
	} else {
		writeFields(&out, list.Map(), fields, "", left)
	}
	for name := range left {
		omitted = append(omitted, name)
	}
	slices.Sort(omitted)
	return out.Bytes(), omitted
}

// writeFields writes the object with fields only, and adds the names of the
// others to left, after prefix.
func writeFields(out *bytes.Buffer, values map[string]gjson.Result, fields []string, prefix string, left map[string]bool) {
	for name := range values {
		if !slices.Contains(fields, name) {
			left[prefix+name] = true
		}
	}
	out.WriteByte('{')
	first := true
	for _, name := range fields {
		v, ok := values[name]
		if !ok {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		key, _ := json.Marshal(name)
		out.Write(key)
		out.WriteByte(':')
		if v.IsObject() {
			writeFields(out, v.Map(), []string{"id", "name"}, name+".", left)
		} else {
			out.WriteString(v.Raw)
		}
	}
	out.WriteByte('}')
}
