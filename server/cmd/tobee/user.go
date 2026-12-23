package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

const userUsage = `usage: tobee user <command>

  list                                      list users
  create <login> [-name N] [-password-stdin]
                                            create a user and their memory folder
  passwd <login>                            set a password, read from stdin
  link <login> <connector> <account>        link a Discord ID or email address
  disable <login> / enable <login>          stop or resume answering a user
  delete <login>                            delete a user (their memory folder is kept)
  unlinked                                  dry run: list memory folders of accounts no
                                            user has linked; tobee no longer answers them

Users normally sign up in the web app. This is the backend's way to change
any user's data; the running instance picks up changes on the
user's next message.`

func userCommand(args []string, stdin io.Reader, stdout io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, userUsage)
		return 2
	}
	dataDir := envOr("DATA_DIR", "data")
	db, err := store.Open(dbPath(dataDir))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()
	memFS, err := sandboxfs.NewFS(dataDir+"/memory", 64*1024)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	svc := &users.Service{DB: db, Memory: memFS, DefaultTimezone: envOr("TZ", "UTC")}
	if err := runUser(context.Background(), svc, args, stdin, stdout); err != nil {
		fmt.Fprintln(os.Stderr, "tobee user:", err)
		return 1
	}
	return 0
}

func runUser(ctx context.Context, svc *users.Service, args []string, stdin io.Reader, stdout io.Writer) error {
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "list":
		list, err := svc.DB.Admin().Users(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tLOGIN\tNAME\tSTATUS\tTIMEZONE\tVERSION")
		for _, u := range list {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", u.ID, u.Login, u.DisplayName, u.Status, u.Timezone, u.Version)
		}
		return tw.Flush()

	case "create":
		fs := flag.NewFlagSet("create", flag.ContinueOnError)
		name := fs.String("name", "", "display name")
		withPassword := fs.Bool("password-stdin", false, "read a password from stdin")
		login, err := parseWithLogin(fs, rest)
		if err != nil {
			return err
		}
		n := users.NewUser{Login: login, DisplayName: *name}
		if *withPassword {
			if n.Password, err = readLine(stdin); err != nil {
				return err
			}
		}
		u, err := svc.Create(ctx, n)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "created %s (%s)\n", u.ID, u.Login)
		return nil

	case "passwd":
		u, err := byLogin(ctx, svc, rest, 1)
		if err != nil {
			return err
		}
		pw, err := readLine(stdin)
		if err != nil {
			return err
		}
		if err := svc.SetPassword(ctx, u.ID, pw); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "password set for %s\n", u.Login)
		return nil

	case "link":
		u, err := byLogin(ctx, svc, rest, 3)
		if err != nil {
			return err
		}
		in, err := svc.Link(ctx, u.ID, rest[1], rest[2])
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "linked %s:%s to %s\n", in.Connector, in.AccountID, u.Login)
		return nil

	case "disable", "enable":
		u, err := byLogin(ctx, svc, rest, 1)
		if err != nil {
			return err
		}
		status := store.StatusActive
		if cmd == "disable" {
			status = store.StatusDisabled
		}
		if err := svc.SetStatus(ctx, u.ID, status); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s is now %s\n", u.Login, status)
		return nil

	case "delete":
		u, err := byLogin(ctx, svc, rest, 1)
		if err != nil {
			return err
		}
		if err := svc.Delete(ctx, u.ID); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "deleted %s; memory kept in %s\n", u.Login, users.MemoryDir(u.ID))
		return nil

	case "unlinked":
		list, err := svc.Unlinked(ctx)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Fprintln(stdout, "every account folder is linked")
			return nil
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "FOLDER\tFILES")
		for _, u := range list {
			fmt.Fprintf(tw, "%s\t%d\n", u.Folder, u.Files)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "\nLink each with: tobee user link <login> <connector> <account>")
		return nil
	}
	return fmt.Errorf("unknown command %q\n\n%s", cmd, userUsage)
}

func parseWithLogin(fs *flag.FlagSet, args []string) (string, error) {
	var login string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		login, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if login == "" && fs.NArg() > 0 {
		login = fs.Arg(0)
	}
	if login == "" {
		return "", fmt.Errorf("a login is required\n\n%s", userUsage)
	}
	return login, nil
}

func byLogin(ctx context.Context, svc *users.Service, args []string, want int) (store.User, error) {
	if len(args) != want {
		return store.User{}, fmt.Errorf("wrong number of arguments\n\n%s", userUsage)
	}
	u, err := svc.DB.Admin().UserByLogin(ctx, args[0])
	if err != nil {
		return store.User{}, fmt.Errorf("user %q: %w", args[0], err)
	}
	return u, nil
}

func readLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
