package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/term"

	"proxai/internal/proxy"
	"proxai/internal/serversetup"
)

const serverUsage = `Usage: proxai server <command>

  list                    Servers in routes.json, their role and how the app reaches them
  key                     The app key: its line for authorized_keys and fingerprint
  add <name> -host H [-port 22] [-login root] [-role exit|relay] [-exit]
          [-fail2ban] [-upgrades] [-wait-idle N] [-city C -country CC] [-console] [-yes] [-fingerprint SHA256:...]
                          Log in with the password (asked, or the first line of stdin), set the
                          server up and save it. The same name again sets the server up again.
                          -console: no password, prints a command to run in the server's console
  check <name>            Log in with the app key and check the server
  migrate <name> [-login root] [-no-awg] [-awg-port N]
                          Update SSH setup and optionally add missing AWG; preserve existing profiles
  remove <name> [-revoke [-login root]]
                          Remove from this Mac; -revoke also removes the app key from the server
  exit <name>             Make this exit server the one in use (reconnects)

The password is used once by this process and is not saved or sent to the daemon.
`

func cmdServer(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "help" {
		fmt.Print(serverUsage)
		return 0
	}
	sub, rest := args[0], args[1:]
	var err error
	switch sub {
	case "list", "ls":
		err = serverList(rest)
	case "key":
		err = serverKey(rest)
	case "add":
		err = serverAdd(rest)
	case "check":
		err = serverCheck(rest)
	case "migrate":
		err = serverMigrate(rest)
	case "remove", "rm":
		err = serverRemove(rest)
	case "exit":
		err = serverExit(rest)
	default:
		fmt.Fprintf(os.Stderr, "Unknown server command: %s\n\n%s", sub, serverUsage)
		return 2
	}
	return exitCode(err)
}

// serverFlags parses "<name> -flags…": the name goes first, flags after it.
func serverFlags(cmd string, args []string, setup func(fs *flag.FlagSet)) (name, cfgPath string, err error) {
	fs := flag.NewFlagSet("proxai server "+cmd, flag.ContinueOnError)
	fs.StringVar(&cfgPath, "config", defaultConfig(), "routes.json path")
	if setup != nil {
		setup(fs)
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	if fs.NArg() > 0 {
		return "", "", fmt.Errorf("unexpected %q", fs.Arg(0))
	}
	return name, cfgPath, nil
}

func serverList(args []string) error {
	_, cfgPath, err := serverFlags("list", args, nil)
	if err != nil {
		return err
	}
	cfg := load(cfgPath)
	if len(cfg.Servers) == 0 {
		fmt.Println(dim("No servers yet: proxai server add <name> -host <address>"))
		return nil
	}
	for _, n := range cfg.ServerNames() {
		s := cfg.Servers[n]
		role := cyan("relay")
		if s.IsExit() {
			role = "exit"
			if n == cfg.ExitName() {
				role = green("exit · in use")
			}
		}
		via := dim("~/.ssh/config, your own key")
		if s.AppManaged() {
			via = s.Addr() + dim(" · app key")
		}
		fmt.Printf("%s %-22s %-16s %s\n", bold(fmt.Sprintf("%-14s", n)), s.City+", "+s.Country, role, via)
	}
	return nil
}

func serverKey(args []string) error {
	_, cfgPath, err := serverFlags("key", args, nil)
	if err != nil {
		return err
	}
	c, err := daemon(cfgPath)
	if err != nil {
		return err
	}
	line, err := c.Key()
	if err != nil {
		return err
	}
	info, err := proxy.ParseKeyInfo(line)
	if err != nil {
		return err
	}
	fmt.Println(line)
	fmt.Println(dim(info.Fingerprint))
	return nil
}

func serverAdd(args []string) error {
	var host, login, role, city, country, fingerprint string
	var port, waitIdle, awgPort int
	var makeExit, f2b, upgrades, console, yes bool
	name, cfgPath, err := serverFlags("add", args, func(fs *flag.FlagSet) {
		fs.StringVar(&host, "host", "", "server address, IP or domain")
		fs.IntVar(&port, "port", 22, "SSH port")
		fs.IntVar(&awgPort, "awg-port", 0, "AmneziaWG UDP port (0: auto, up to three attempts)")
		fs.StringVar(&login, "login", "root", "login with a password: root or a user with sudo")
		fs.StringVar(&role, "role", "exit", "exit: traffic leaves from here; relay: only passes the connection on")
		fs.BoolVar(&makeExit, "exit", false, "make it the exit server in use")
		fs.BoolVar(&f2b, "fail2ban", false, "install fail2ban")
		fs.BoolVar(&upgrades, "upgrades", false, "turn on automatic security updates")
		fs.IntVar(&waitIdle, "wait-idle", 0, "seconds to wait for open tunnels to close before installing packages (script default 120)")
		fs.StringVar(&city, "city", "", "city, found by IP when empty")
		fs.StringVar(&country, "country", "", "country code, found by IP when empty")
		fs.BoolVar(&console, "console", false, "no password: print a command to run in the server's console")
		fs.BoolVar(&yes, "yes", false, "trust a new server's key without asking; changed keys require -fingerprint")
		fs.StringVar(&fingerprint, "fingerprint", "", "explicit expected SSH SHA256 fingerprint")
	})
	switch {
	case err != nil:
		return err
	case name == "":
		return errors.New("name the server: server add <name> -host <address>")
	case host == "":
		return errors.New("-host is required")
	case awgPort != 0 && (awgPort < 1024 || awgPort > 65535):
		return errors.New("-awg-port must be between 1024 and 65535, or 0 for automatic")
	case role != "exit" && role != "relay":
		return fmt.Errorf("-role %q: exit or relay", role)
	}
	if err := proxy.ValidServerName(name); err != nil {
		return err
	}
	cfg := load(cfgPath)
	old, replacing := cfg.Servers[name]

	c, err := daemon(cfgPath)
	if err != nil {
		return err
	}
	pub, err := c.Key()
	if err != nil {
		return fmt.Errorf("app key: %w", err)
	}

	addr := serversetup.Addr(host, port)
	fmt.Printf("%s proxai — %s %s (%s)\n", yellow("●"), bold(yellow("add server")), bold(name), addr)
	key, err := serversetup.ProbeHostKey(addr)
	if err != nil {
		return err
	}
	// Renaming must not bypass the stored fingerprint for the same address.
	for _, saved := range cfg.Servers {
		if saved.AppManaged() && saved.Addr() == addr && saved.HostKey != "" {
			if changedHostKey(key, saved) {
				old, replacing = saved, true
				break
			}
		}
	}
	if err := trustKey(name, key, old, replacing, yes, fingerprint); err != nil {
		return err
	}

	opts := serversetup.Options{PubKey: pub, Role: role, Fail2ban: f2b, Upgrades: upgrades, WaitIdle: waitIdle}
	if exit := cfg.ExitName(); role == "relay" && exit != "" && cfg.Servers[exit].AppManaged() {
		opts.ExitAddr = cfg.Servers[exit].Addr()
	}
	facts := map[string]string{}
	var awgClient *ssh.Client
	var awgTarget serversetup.Target
	defer func() {
		if awgClient != nil {
			awgClient.Close()
		}
	}()
	if console {
		fmt.Println("\nRun this on the server as root (hosting panel console, or ssh with your own key):")
		fmt.Println()
		fmt.Println(serversetup.PasteCommand(opts))
		fmt.Println()
		fmt.Print("When it prints ::done, press Enter… ")
		bufio.NewReader(os.Stdin).ReadString('\n')
	} else {
		password, err := readPassword(fmt.Sprintf("%s@%s password: ", login, host))
		if err != nil {
			return err
		}
		t := serversetup.Target{Addr: addr, Login: login, Password: password}
		client, err := serversetup.Connect(t, key)
		if err != nil {
			return err
		}
		facts, err = serversetup.Run(context.Background(), client, t, "setup", opts, printEvent)
		if err != nil {
			client.Close()
			return err
		}
		awgClient = client
		awgTarget = t
	}

	if city == "" {
		city = facts["city"]
	}
	if country == "" {
		country = facts["country"]
	}
	if city == "" {
		return errors.New("the city was not found by IP, pass -city and -country")
	}
	isExit := role == "exit"
	srv := proxy.Server{Host: host, HostKey: proxy.HostKeyLine(key), ExitServer: &isExit, City: city, Country: country}
	if port != 22 {
		srv.Port = port
	}
	if isExit {
		srv.ExpectedIP = facts["public_ip"] // empty: the daemon takes what it sees
	}

	fmt.Printf("\n%s logging in with the app key and saving…\n", dim("●"))
	res, err := c.AddServer(name, srv, makeExit)
	if res != nil {
		printServerCheck(res)
	}
	if err != nil {
		return err
	}
	var expectedIdentity string
	if currentCfg, loadErr := proxy.LoadConfig(cfgPath); loadErr == nil {
		if current, ok := currentCfg.Servers[name]; ok && current.AppManaged() && current.Addr() == srv.Addr() && current.HostKey == srv.HostKey && current.IsExit() == srv.IsExit() && (srv.ExpectedIP == "" || current.ExpectedIP == srv.ExpectedIP) {
			expectedIdentity = proxy.ManagedAWGTargetIdentity(current)
			cfg = currentCfg
		}
	}

	if awgClient != nil && hasExistingAWG(cfg, name, addr) {
		fmt.Println("SSH updated; existing AmneziaWG profile preserved.")
	} else if awgClient != nil && expectedIdentity == "" {
		fmt.Fprintln(os.Stderr, "SSH saved; server configuration changed; AWG skipped")
	} else if awgClient != nil {
		fmt.Println("SSH saved. Setting up optional AmneziaWG route…")
		var awgExitIP, id string
		var port int
		var proof serversetup.AWGCleanupProof
		profile, err := serversetup.ProvisionAWG(context.Background(), awgClient, awgTarget, host, serversetup.AWGOptions{Port: awgPort, ExpectedIP: facts["public_ip"], ObservedIP: &awgExitIP, AppPublicKey: pub, ServiceID: &id, AssignedPort: &port, CleanupProof: &proof}, printEvent)
		if err != nil {
			fmt.Fprintln(os.Stderr, "AWG unavailable; SSH remains saved:", err)
		} else if err := c.AddManagedAWGIfAbsent(name, name, awgExitIP, string(profile), expectedIdentity); err != nil {
			reportAWGSaveError(awgClient, awgTarget, id, port, proof, err)
		}

	} else if console {
		fmt.Fprintln(os.Stderr, "Console setup added SSH only; AWG requires setup with login and password.")
	}
	fmt.Printf("\n%s %s saved\n", green("●"), bold(name))
	return nil
}

func changedHostKey(key ssh.PublicKey, old proxy.Server) bool {
	if old.HostKey == "" {
		return false
	}
	prev, err := proxy.ParseHostKey(old.HostKey)
	return err != nil || string(prev.Marshal()) != string(key.Marshal())
}
func trustKey(name string, key ssh.PublicKey, old proxy.Server, replacing, yes bool, fingerprint ...string) error {
	fp := ssh.FingerprintSHA256(key)
	if replacing && old.HostKey != "" {
		if prev, err := proxy.ParseHostKey(old.HostKey); err == nil && string(prev.Marshal()) != string(key.Marshal()) {
			fmt.Println(red("  ! The server's key has changed since it was added."))
			fmt.Println(red("    Expected after a reinstall. If the server was not reinstalled, someone may be in between."))
			fmt.Printf("    was %s\n", ssh.FingerprintSHA256(prev))
		}
	}
	fmt.Printf("  Server fingerprint %s %s\n", key.Type(), bold(fp))
	fmt.Println(dim("  Check on the server: ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub"))
	if len(fingerprint) > 0 && fingerprint[0] != "" {
		if fingerprint[0] != fp {
			return errors.New("server fingerprint does not match the expected fingerprint")
		}
		return nil
	}
	if yes && replacing && changedHostKey(key, old) {
		return errors.New("changed SSH host key requires explicit verification with -fingerprint " + fp)
	}
	if yes {
		return nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("confirm the key: run in a terminal or pass -yes")
	}
	fmt.Print("  Trust this key? [y/N] ")
	ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		return errors.New("not trusted, nothing changed on the server")
	}
	return nil
}

// readPassword asks on the terminal, or reads the first line of stdin.
func readPassword(prompt string) (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "  "+prompt)
		p, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return string(p), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("no password on stdin")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func printEvent(ev serversetup.Event) {
	switch ev.Kind {
	case "step":
		fmt.Printf("  %s %s\n", dim("…"), ev.Text)
	case "ok":
		fmt.Printf("  %s %s %s\n", green("✓"), ev.ID, dim(ev.Text))
	case "warn":
		fmt.Printf("  %s %s %s\n", yellow("!"), ev.ID, yellow(ev.Text))
	case "fail":
		fmt.Printf("  %s %s %s\n", red("✗"), ev.ID, red(ev.Text))
	case "fact", "done":
	default:
		fmt.Println(dim("    " + ev.Text))
	}
}

func printServerCheck(r *proxy.ServerCheck) {
	if r.PingMs > 0 {
		fmt.Printf("  %s app key accepted · ping %d ms\n", green("✓"), r.PingMs)
	}
	if r.Exit != nil {
		fmt.Printf("  %s Exit IP  %s\n", mark(r.Exit.OK), exitLine(r.Exit))
	}
	if r.API != nil {
		fmt.Printf("  %s Claude   %s\n", mark(r.API.OK), apiLine(r.API))
	}
	if r.Reaches != "" {
		fmt.Printf("  %s reaches the exit server %s\n", green("✓"), r.Reaches)
	}
	if r.Error != "" {
		fmt.Printf("  %s %s\n", red("✗"), r.Error)
	}
}

func hasExistingAWG(cfg *proxy.Config, name, addr string) bool {
	return serversetup.ExistingAWG(cfg, name, addr)
}
func serverMigrate(args []string) error {
	var login string
	var noAWG bool
	var awgPort int
	name, cfgPath, err := serverFlags("migrate", args, func(fs *flag.FlagSet) {
		fs.StringVar(&login, "login", "root", "administrative SSH login")
		fs.BoolVar(&noAWG, "no-awg", false, "only update SSH")
		fs.IntVar(&awgPort, "awg-port", 0, "optional UDP port (0 selects automatically)")
	})
	if awgPort != 0 && (awgPort < 1024 || awgPort > 65535) {
		return errors.New("invalid AWG UDP port")
	}
	if err != nil {
		return err
	}
	cfg := load(cfgPath)
	srv, ok := cfg.Servers[name]
	if !ok || !srv.AppManaged() {
		return fmt.Errorf("no app-managed server %q", name)
	}
	key, err := proxy.ParseHostKey(srv.HostKey)
	if err != nil {
		return err
	}
	c, err := daemon(cfgPath)
	if err != nil {
		return err
	}
	pub, err := c.Key()
	if err != nil {
		return err
	}
	password, err := readPassword(fmt.Sprintf("%s@%s password: ", login, srv.Host))
	if err != nil {
		return err
	}
	role, exitAddr := "relay", ""
	if srv.IsExit() {
		role = "exit"
	} else if exit := cfg.ExitName(); exit != "" && cfg.Servers[exit].AppManaged() {
		exitAddr = cfg.Servers[exit].Addr()
	}
	target := serversetup.Target{Addr: srv.Addr(), Login: login, Password: password}
	ctx := context.Background()
	client, _, err := serversetup.OpenUpdatedSSH(ctx, target, key, pub, role, exitAddr, printEvent)
	if err != nil {
		return err
	}
	defer client.Close()
	fmt.Println("SSH configuration updated. Existing routes and profiles were not changed.")
	fresh, err := proxy.LoadConfig(cfgPath)
	if err != nil || !serversetup.UpgradeAWGTargetUnchanged(fresh, name, srv) {
		return errors.New("SSH settings updated, but app-key connection is unconfirmed: server configuration changed or could not be rechecked")
	}
	check, err := c.CheckServer(name)
	if err != nil {
		return fmt.Errorf("SSH settings updated, but app-key connection is unconfirmed: %w", err)
	}
	if check == nil || !check.OK {
		if check != nil {
			return fmt.Errorf("SSH settings updated, but app-key connection is unconfirmed: %s", check.Error)
		}
		return errors.New("SSH settings updated, but app-key connection is unconfirmed")
	}
	fresh, err = proxy.LoadConfig(cfgPath)
	if err != nil || !serversetup.UpgradeAWGTargetUnchanged(fresh, name, srv) {
		return errors.New("SSH settings updated, but server configuration changed during verification")
	}
	fmt.Println("App-key SSH verification passed.")
	if noAWG {
		return nil
	}

	if hasExistingAWG(fresh, name, srv.Addr()) {
		fmt.Println("Existing AmneziaWG profile preserved.")
		return nil
	}
	if !serversetup.UpgradeAWGTargetUnchanged(fresh, name, srv) {
		fmt.Fprintln(os.Stderr, "SSH updated; AWG skipped: server configuration changed")
		return nil
	}
	profileName, err := serversetup.NewAWGProfileName(fresh, name)
	if err != nil {
		fmt.Fprintln(os.Stderr, "SSH updated; AWG skipped:", err)
		return nil
	}
	var ip, id string
	var port int
	var proof serversetup.AWGCleanupProof
	profile, err := serversetup.ProvisionAWG(ctx, client, target, srv.Host, serversetup.AWGOptions{Port: awgPort, ExpectedIP: srv.ExpectedIP, ObservedIP: &ip, AppPublicKey: pub, ServiceID: &id, AssignedPort: &port, CleanupProof: &proof}, printEvent)
	if err != nil {
		fmt.Fprintln(os.Stderr, "SSH updated; optional AWG unavailable:", err)
		return nil
	}
	if err := c.AddManagedAWGIfAbsent(profileName, name, ip, string(profile), proxy.ManagedAWGTargetIdentity(srv)); err != nil {
		reportAWGSaveError(client, target, id, port, proof, err)
		return nil
	}
	fmt.Println("New AmneziaWG profile added:", profileName)

	return nil
}

func reportAWGSaveError(client *ssh.Client, target serversetup.Target, id string, port int, proof serversetup.AWGCleanupProof, err error) {
	if errors.Is(err, proxy.ErrManagedAWGExists) || errors.Is(err, proxy.ErrManagedAWGTargetChanged) {
		if cleanupErr := serversetup.RemoveProvisionedAWG(client, target, id, port, proof); cleanupErr != nil {
			fmt.Fprintln(os.Stderr, "SSH ready; existing AWG kept, cleanup of new service failed:", cleanupErr)
		} else {
			if errors.Is(err, proxy.ErrManagedAWGExists) {
				fmt.Println("SSH ready; existing AWG profile preserved.")
			} else {
				fmt.Fprintln(os.Stderr, "SSH ready; server configuration changed; new AWG service removed.")
			}
		}
		return
	}
	fmt.Fprintln(os.Stderr, "SSH ready; could not confirm AWG profile save; remote service proxai-awg-"+id+" retained:", err)
}

func serverCheck(args []string) error {
	name, cfgPath, err := serverFlags("check", args, nil)
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New("name the server: server check <name>")
	}
	c, err := daemon(cfgPath)
	if err != nil {
		return err
	}
	res, err := c.CheckServer(name)
	if err != nil {
		return err
	}
	printServerCheck(res)
	if !res.OK {
		return errors.New(name + " failed the check")
	}
	return nil
}

func serverRemove(args []string) error {
	var revoke bool
	var login string
	name, cfgPath, err := serverFlags("remove", args, func(fs *flag.FlagSet) {
		fs.BoolVar(&revoke, "revoke", false, "also remove the app key and its AmneziaWG services (asks for the password)")
		fs.StringVar(&login, "login", "root", "login for -revoke")
	})
	if err != nil {
		return err
	}
	cfg := load(cfgPath)
	s, ok := cfg.Servers[name]
	if !ok {
		return fmt.Errorf("no server %q", name)
	}
	c, err := daemon(cfgPath)
	if err != nil {
		return err
	}
	if revoke {
		if !s.AppManaged() {
			return fmt.Errorf("%s uses your own SSH key, there is no app key on it to remove", name)
		}
		if err := revokeKey(c, s, login); err != nil {
			return fmt.Errorf("could not revoke all access; some server changes may already have occurred, and the server stays on this Mac: %w", err)
		}
	}
	if err := c.RemoveServer(name); err != nil {
		return err
	}
	fmt.Printf("%s %s removed from this Mac\n", green("●"), bold(name))
	return nil
}

func revokeKey(c *proxy.Client, s proxy.Server, login string) error {
	pub, err := c.Key()
	if err != nil {
		return err
	}
	key, err := proxy.ParseHostKey(s.HostKey)
	if err != nil {
		return err
	}
	password, err := readPassword(fmt.Sprintf("%s@%s password: ", login, s.Host))
	if err != nil {
		return err
	}
	t := serversetup.Target{Addr: s.Addr(), Login: login, Password: password}
	client, err := serversetup.Connect(t, key)
	if err != nil {
		return err
	}
	defer client.Close()
	_, err = serversetup.Run(context.Background(), client, t, "revoke", serversetup.Options{PubKey: pub}, printEvent)
	return err
}

func serverExit(args []string) error {
	name, cfgPath, err := serverFlags("exit", args, nil)
	if err != nil {
		return err
	}
	cfg := load(cfgPath)
	d := cfg.Draft()
	d.ActiveExit = name
	next, err := d.Revalidate()
	if err != nil {
		return err
	}
	c, err := daemon(cfgPath)
	if err != nil {
		return err
	}
	if err := c.PutConfig(next); err != nil {
		return err
	}
	fmt.Printf("%s exit server: %s (%s, %s)\n", green("●"), bold(name), next.Servers[name].City, next.Servers[name].Country)
	return nil
}
