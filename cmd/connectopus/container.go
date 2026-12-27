package main

import (
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func containerCommand() *cobra.Command {
	group := &cobra.Command{Use: "container", Short: "Manage a node's containers"}
	flags := group.PersistentFlags()
	flags.StringVar(&keyText, "text", "", "Text to search for in SSH keys from agent")
	flags.StringVar(&keyFile, "key", "", "SSH private key file")
	flags.StringVar(&socketFile, "socketfile", "", "Control socket path")
	flags.StringVar(&socketNode, "node", "", "Local node to connect to")
	flags.StringVar(&proxyTo, "proxy-to", "", "Target node on the mesh")
	for _, op := range []struct{ use, short string }{
		{"status", "List containers and their current state"},
		{"logs NAME", "Show the last 200 log lines"},
		{"pull NAME", "Queue an image pull and recreate if changed"},
		{"restart NAME", "Recreate a container from the local image"},
	} {
		args := cobra.ExactArgs(1)
		if op.use == "status" {
			args = cobra.NoArgs
		}
		group.AddCommand(&cobra.Command{Use: op.use, Short: op.short, Args: args, RunE: runContainerCommand})
	}
	return group
}

func runContainerCommand(cmd *cobra.Command, args []string) error {
	client, err := newClient(proxyTo)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	switch cmd.Name() {
	case "status":
		result, err := client.ListContainers(ctx)
		if err != nil {
			return err
		}
		out := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(out, "NAME\tADDRESS\tSTATE\tRESTARTS\tIMAGE\tIMAGE ID\tLAST ERROR")
		for _, c := range result.Containers {
			_, _ = fmt.Fprintf(out, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", c.Name, c.Address, c.State, c.Restarts, c.Image, c.ImageID, c.LastError)
		}
		return out.Flush()
	case "logs":
		result, err := client.ContainerLogs(ctx, args[0])
		if err != nil {
			return err
		}
		fmt.Print(result.ContainerLogs)
	case "pull":
		_, err = client.PullContainer(ctx, args[0])
	case "restart":
		_, err = client.RestartContainer(ctx, args[0])
	}
	return err
}
