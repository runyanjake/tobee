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
  create <email> -first F [-last L] [-password-stdin]
                                            create a user and their memory folder
  email <email> <new-email>                 change the email a user signs in with
  passwd <email>                            set a password, read from stdin
  link <email> <connector> <account>        link a Discord ID or email address
  disable <email> / enable <email>          stop or resume answering a user
  delete <email>                            delete a user (their memory folder is kept)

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
		fmt.Fprintln(tw, "ID\tEMAIL\tNAME\tSTATUS\tTIMEZONE\tVERSION")
		for _, u := range list {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", u.ID, u.Email, u.Name(), u.Status, u.Timezone, u.Version)
		}
		return tw.Flush()

	case "create":
		fs := flag.NewFlagSet("create", flag.ContinueOnError)
		first := fs.String("first", "", "first name")
		last := fs.String("last", "", "last name")
		withPassword := fs.Bool("password-stdin", false, "read a password from stdin")
		email, err := parseWithEmail(fs, rest)
		if err != nil {
			return err
		}
		n := users.NewUser{Email: email, FirstName: *first, LastName: *last}
		if *withPassword {
			if n.Password, err = readLine(stdin); err != nil {
				return err
			}
		}
		u, err := svc.Create(ctx, n)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "created %s (%s)\n", u.ID, u.Email)
		return nil

	case "email":
		u, err := byEmail(ctx, svc, rest, 2)
		if err != nil {
			return err
		}
		if err := svc.SetEmail(ctx, u.ID, rest[1]); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s now signs in as %s\n", u.ID, store.NormalizeEmail(rest[1]))
		return nil

	case "passwd":
		u, err := byEmail(ctx, svc, rest, 1)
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
		fmt.Fprintf(stdout, "password set for %s\n", u.Email)
		return nil

	case "link":
		u, err := byEmail(ctx, svc, rest, 3)
		if err != nil {
			return err
		}
		in, err := svc.Link(ctx, u.ID, rest[1], rest[2])
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "linked %s:%s to %s\n", in.Connector, in.AccountID, u.Email)
		return nil

	case "disable", "enable":
		u, err := byEmail(ctx, svc, rest, 1)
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
		fmt.Fprintf(stdout, "%s is now %s\n", u.Email, status)
		return nil

	case "delete":
		u, err := byEmail(ctx, svc, rest, 1)
		if err != nil {
			return err
		}
		if err := svc.Delete(ctx, u.ID); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "deleted %s; memory kept in %s\n", u.Email, users.MemoryDir(u.ID))
		return nil
	}
	return fmt.Errorf("unknown command %q\n\n%s", cmd, userUsage)
}

func parseWithEmail(fs *flag.FlagSet, args []string) (string, error) {
	var email string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		email, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if email == "" && fs.NArg() > 0 {
		email = fs.Arg(0)
	}
	if email == "" {
		return "", fmt.Errorf("an email is required\n\n%s", userUsage)
	}
	return email, nil
}

func byEmail(ctx context.Context, svc *users.Service, args []string, want int) (store.User, error) {
	if len(args) != want {
		return store.User{}, fmt.Errorf("wrong number of arguments\n\n%s", userUsage)
	}
	u, err := svc.DB.Admin().UserByEmail(ctx, args[0])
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
