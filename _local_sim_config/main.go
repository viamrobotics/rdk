package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"go.viam.com/rdk/app"
	"go.viam.com/rdk/logging"
)

const partID = "c8142b51-0c65-4603-9fe8-2f7d65e6a4fd"

func main() {
	ctx := context.Background()
	vc, err := app.ConnectFromCLIToken(ctx, logging.NewLogger("cfg"))
	if err != nil {
		fmt.Println("connect:", err)
		os.Exit(1)
	}
	defer vc.Close()
	ac := vc.AppClient()
	part, _, err := ac.GetRobotPart(ctx, partID)
	if err != nil {
		fmt.Println("get:", err)
		os.Exit(1)
	}
	edits := map[string]map[string]interface{}{}
	if err := json.Unmarshal([]byte(os.Args[1]), &edits); err != nil {
		fmt.Println("args:", err)
		os.Exit(1)
	}
	cfg := part.RobotConfig
	found := 0
	for _, c := range cfg["components"].([]interface{}) {
		m := c.(map[string]interface{})
		if e, ok := edits[m["name"].(string)]; ok {
			for k, v := range e {
				m[k] = v
			}
			found++
		}
	}
	if found != len(edits) {
		fmt.Printf("found %d of %d components\n", found, len(edits))
		os.Exit(1)
	}
	if _, err := ac.UpdateRobotPart(ctx, partID, part.Name, cfg); err != nil {
		fmt.Println("update:", err)
		os.Exit(1)
	}
	fmt.Println("updated")
}
