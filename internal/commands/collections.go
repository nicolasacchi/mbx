package commands

import (
	"strconv"

	"github.com/spf13/cobra"
	"github.com/tidwall/gjson"

	"github.com/nicolasacchi/mbx/internal/output"
)

var collectionsCmd = &cobra.Command{
	Use:     "collections",
	Aliases: []string{"col"},
	Short:   "List collections (folders) and their items",
}

var collectionsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all collections",
	RunE: func(cmd *cobra.Command, args []string) error {
		c, _, err := getClient()
		if err != nil {
			return err
		}
		resp, err := c.Get(ctxBg(), "/api/collection", nil)
		if err != nil {
			return err
		}
		if data := gjson.GetBytes(resp, "data"); data.IsArray() {
			return printList(cmd, "collections.list", []byte(data.Raw))
		}
		return printList(cmd, "collections.list", resp)
	},
}

var collectionsItemsCmd = &cobra.Command{
	Use:   "items <id|root>",
	Short: "List items in a collection (root: the top level)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		segment := args[0]
		if segment != "root" { // the id that collections list gives to the top level
			id, err := validateID(segment)
			if err != nil {
				return err
			}
			segment = strconv.Itoa(id)
		}
		c, _, err := getClient()
		if err != nil {
			return err
		}
		resp, err := c.Get(ctxBg(), "/api/collection/"+segment+"/items", nil)
		if err != nil {
			return err
		}
		return output.PrintData("collections.items", resp, jsonFlag, jqFlag)
	},
}

func init() {
	addListFlags(collectionsListCmd)
	collectionsCmd.AddCommand(collectionsListCmd, collectionsItemsCmd)
}
