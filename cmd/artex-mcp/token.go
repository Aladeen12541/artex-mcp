package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"artex-mcp/internal/core"
)

func runToken(args []string) error {
	if len(args) == 0 {
		return errors.New("token needs a subcommand: add|list|revoke|grant|ungrant")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "add":
		return tokenAdd(rest)
	case "list":
		return tokenList(rest)
	case "revoke":
		return tokenRevoke(rest)
	case "grant":
		return tokenGrant(rest)
	case "ungrant":
		return tokenUngrant(rest)
	default:
		return fmt.Errorf("unknown token subcommand %q", sub)
	}
}

func tokenAdd(args []string) error {
	fs := newFlagSet("token add")
	cfgPath := fs.String("config", "", "configuration file")
	label := fs.String("label", "", "the agent label (1-63 chars of a-z 0-9 . _ -)")
	createTasks := fs.Bool("create-tasks", false, "also allow this principal to create tasks")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *label == "" {
		return errors.New("token add needs --label")
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	admin, store, err := openAdmin(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	tok, err := admin.AddToken(*label)
	if err != nil {
		return err
	}
	if *createTasks {
		if err := admin.SetCreateTasks(*label, true); err != nil {
			return err
		}
	}
	fmt.Printf("created token for %q%s\n", *label, createTasksSuffix(*createTasks))
	fmt.Println("token (shown once; store it securely):")
	fmt.Println(tok)
	return nil
}

func tokenList(args []string) error {
	fs := newFlagSet("token list")
	cfgPath := fs.String("config", "", "configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	admin, store, err := openAdmin(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	infos, err := admin.List(ctx)
	if err != nil {
		return err
	}
	if len(infos) == 0 {
		fmt.Println("no tokens")
		return nil
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Label < infos[j].Label })
	for _, p := range infos {
		fmt.Printf("%s  id=%s  create_tasks=%t  created=%s\n", p.Label, p.ID, p.CreateTasks, p.CreatedAt.Format("2006-01-02"))
		for _, g := range p.Grants {
			fmt.Printf("    grant   task=%s  %s\n", g.Task, grantsText(g.Grants))
		}
		for _, a := range p.AutoGrants {
			fmt.Printf("    auto    task=%d  %s  (%s)\n", a.TaskID, a.Grant, a.Source)
		}
	}
	return nil
}

func tokenRevoke(args []string) error {
	fs := newFlagSet("token revoke")
	cfgPath := fs.String("config", "", "configuration file")
	label := fs.String("label", "", "the agent label to revoke")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *label == "" {
		return errors.New("token revoke needs --label")
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	admin, store, err := openAdmin(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := admin.Revoke(ctx, *label); err != nil {
		return err
	}
	fmt.Printf("revoked %q\n", *label)
	return nil
}

func tokenGrant(args []string) error {
	fs := newFlagSet("token grant")
	cfgPath := fs.String("config", "", "configuration file")
	label := fs.String("label", "", "the agent label")
	task := fs.String("task", "", "the task id, or * for every task")
	createTasks := fs.Bool("create-tasks", false, "also allow this principal to create tasks")
	if err := fs.Parse(args); err != nil {
		return err
	}
	grants, err := parseGrants(trimList(strings.Split(strings.Join(fs.Args(), ","), ",")))
	if err != nil {
		return err
	}
	if *label == "" {
		return errors.New("token grant needs --label")
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	admin, store, err := openAdmin(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	if *createTasks {
		if err := admin.SetCreateTasks(*label, true); err != nil {
			return err
		}
	}
	if *task != "" && len(grants) > 0 {
		if err := admin.Grant(*label, *task, grants...); err != nil {
			return err
		}
		fmt.Printf("granted %s on task %s to %q\n", grantsText(grants), *task, *label)
	} else if !*createTasks {
		return errors.New("nothing to do: pass --task <id> with grant names, and/or --create-tasks")
	}
	if *createTasks {
		fmt.Printf("%q may create tasks\n", *label)
	}
	return nil
}

func tokenUngrant(args []string) error {
	fs := newFlagSet("token ungrant")
	cfgPath := fs.String("config", "", "configuration file")
	label := fs.String("label", "", "the agent label")
	task := fs.String("task", "", "the task id, or * for every task")
	createTasks := fs.Bool("create-tasks", false, "revoke the create-tasks permission")
	if err := fs.Parse(args); err != nil {
		return err
	}
	grants, err := parseGrants(trimList(strings.Split(strings.Join(fs.Args(), ","), ",")))
	if err != nil {
		return err
	}
	if *label == "" {
		return errors.New("token ungrant needs --label")
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	admin, store, err := openAdmin(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	if *createTasks {
		if err := admin.SetCreateTasks(*label, false); err != nil {
			return err
		}
		fmt.Printf("%q may no longer create tasks\n", *label)
	}
	if *task != "" && len(grants) > 0 {
		if err := admin.Ungrant(ctx, *label, *task, grants...); err != nil {
			return err
		}
		fmt.Printf("removed %s on task %s from %q\n", grantsText(grants), *task, *label)
		fmt.Println("note: an addressed agent regains session+review on its next addressed turn; to cut access, switch its profile or revoke the token")
	} else if !*createTasks {
		return errors.New("nothing to do: pass --task <id> with grant names, and/or --create-tasks")
	}
	return nil
}

func grantsText(gs []core.Grant) string {
	if len(gs) == 0 {
		return "(no grants)"
	}
	parts := make([]string, len(gs))
	for i, g := range gs {
		parts[i] = string(g)
	}
	return strings.Join(parts, ",")
}

func createTasksSuffix(on bool) string {
	if on {
		return " (may create tasks)"
	}
	return ""
}
