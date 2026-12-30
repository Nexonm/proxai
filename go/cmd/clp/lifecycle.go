package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"proxai/internal/proxy"
)

const logMaxBytes = 5 << 20

// daemon returns a client to the running daemon, starting one in the
// background as this user when none answers (no service installed).
func daemon(cfgPath string) (*proxy.Client, error) {
	c := proxy.NewClient()
	if c.Alive() {
		return c, nil
	}
	if err := proxy.CheckRuntime(); err != nil {
		return nil, fmt.Errorf("cannot safely access IPC; repair the installed service if present: %w", err)
	}
	if os.Getenv("CLP_RUNTIME_DIR") == "" && serviceIPCInstalled() {
		return nil, errors.New("installed service is unavailable; repair it instead of starting another daemon")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "run", "-idle", "-config", cfgPath)
	f, err := openLog()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = f
	defer f.Close()
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	cmd.Process.Release()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if c.Alive() {
			return c, nil
		}
	}
	return nil, errors.New("daemon did not start, log: " + proxy.LogPath())
}

func openLog() (*os.File, error) { return proxy.OpenLog(true) }
func logSize() int64 {
	f, err := proxy.OpenLog(false)
	if err != nil {
		return 0
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0
	}
	return fi.Size()
}

// call runs one daemon command and prints what the daemon logged meanwhile,
// then the status.
func call(cfgPath, title, path string) error {
	fmt.Printf("%s proxai — %s\n", yellow("●"), bold(yellow(title)))
	c, err := daemon(cfgPath)
	if err != nil {
		return err
	}
	offset := logSize()
	err = c.Post(path)
	printLogSince(offset)
	if st, serr := c.Status(true); serr == nil {
		fmt.Println()
		printStatus(st)
	}
	return err
}

func printLogSince(offset int64) {
	f, err := proxy.OpenLog(false)
	if err != nil {
		return
	}
	defer f.Close()
	f.Seek(offset, io.SeekStart)
	data, _ := io.ReadAll(f)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			fmt.Println(dim("  " + line))
		}
	}
}

func down(cfg *proxy.Config) error {
	c := proxy.NewClient()
	if !c.Alive() {
		fmt.Printf("%s proxai — %s\n", dim("●"), dim("not running"))
		if proxy.PortUp(cfg.Listen.SOCKS) || proxy.PortUp(cfg.Listen.HTTP) {
			fmt.Println(yellow("  Ports are held by another program (python proxai?), left alone"))
		}
		return nil
	}
	if err := c.Post("/down"); err != nil {
		return err
	}
	fmt.Printf("%s proxai — %s\n", red("●"), bold(red("stopped")))
	fmt.Println(cyan("\n  → up"))
	return nil
}

func cmdManual(args []string) int {
	opt := ""
	if len(args) > 0 {
		opt = args[0]
	}
	switch opt {
	case "-list", "-l", "--list", "list", "ls":
		o, _ := parseArgs("manual -list", args[1:], "", "")
		manualList(o.load())
		return 0
	case "-s", "-server", "--server", "server":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			fmt.Fprintln(os.Stderr, "manual -server: route name required")
			manualUsage(load(defaultConfig()), os.Stderr)
			return 2
		}
		o, _ := parseArgs("manual -s <route>", args[2:], "", "")
		cfg := o.load()
		route := cfg.FindRoute(args[1])
		if route == nil {
			var names []string
			for _, r := range cfg.Routes {
				names = append(names, r.Name)
			}
			fmt.Fprintf(os.Stderr, "Unknown route: %s  (available: %s; see: manual -list)\n", args[1], strings.Join(names, ", "))
			return 1
		}
		// The daemon pins the route only once it works, otherwise it goes back to auto.
		return exitCode(call(o.config, "starting (manual: "+route.Name+")", "/up?route="+url.QueryEscape(route.Name)))
	case "-h", "--help", "help":
		o, _ := parseArgs("manual -h", args[1:], "", "")
		manualUsage(o.load(), os.Stdout)
		return 0
	default:
		if opt != "" {
			fmt.Fprintf(os.Stderr, "Unknown manual option: %s\n\n", opt)
		}
		manualUsage(load(defaultConfig()), os.Stderr)
		return 2
	}
}

func manualUsage(cfg *proxy.Config, w io.Writer) {
	fmt.Fprint(w, `Usage: proxai manual <option>

Pick the SSH route by hand instead of the auto fallback.

Options:
  -list, -l                List routes (● = active now, ★ = pinned)
  -s, -server <route>      Connect via <route> only, no fallback. The route stays
                           pinned: restart reuses it until a plain up.
  -h, --help               Show this help

Routes (name / aliases):
`)
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		names := strings.Join(append([]string{r.Name}, r.Aliases...), ", ")
		fmt.Fprintf(w, "  %-26s %s\n", names, cfg.Diagram(r))
	}
	fmt.Fprint(w, `
Examples:
  proxai manual -list
  proxai manual -s fr
  proxai up                 # back to auto
`)
}

func manualList(cfg *proxy.Config) {
	active, pin := "", ""
	if st, err := proxy.NewClient().Status(false); err == nil {
		if st.Route != nil {
			active = st.Route.Name
		}
		if st.Pinned {
			pin = active
		}
	}
	mode := "auto"
	if pin != "" {
		mode = "manual " + pin
	}
	fmt.Printf("Routes  (auto order top to bottom; mode: %s)\n\n", mode)
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		mark, star := " ", " "
		if r.Name == active {
			mark = green("●")
		}
		if r.Name == pin {
			star = yellow("★")
		}
		fmt.Printf("  %s%s %s %-26s %s\n", mark, star, bold(cyan(fmt.Sprintf("%-7s", r.Name))), cfg.Title(r), dim(cfg.Diagram(r)))
	}
	fmt.Println(cyan("\n  → manual -s <name> · up (auto) · manual -h"))
}

// proxyEnv is the environment for programs that should go through the proxy.
func proxyEnv(cfg *proxy.Config) (proxyURL string, vars []string) {
	proxyURL = "http://" + cfg.Listen.HTTP
	noProxy := strings.Join(cfg.NoProxy, ",")
	return proxyURL, []string{"HTTP_PROXY=" + proxyURL, "HTTPS_PROXY=" + proxyURL, "NO_PROXY=" + noProxy}
}

func cmdEnv(cfg *proxy.Config) int {
	_, vars := proxyEnv(cfg)
	for _, v := range vars {
		k, val, _ := strings.Cut(v, "=")
		fmt.Printf("export %s=%q\n", k, val)
	}
	fmt.Fprintln(os.Stderr, "\n# Eval in your shell: eval \"$(proxai env)\"")
	return 0
}

func requireHTTP(proxyURL string) bool {
	if proxy.PortUp(strings.TrimPrefix(proxyURL, "http://")) {
		return true
	}
	fmt.Fprintf(os.Stderr, "HTTP proxy is not listening on %s.\nRun: proxai up\n", proxyURL)
	return false
}

func cmdCLI(cfg *proxy.Config, args []string) int {
	proxyURL, vars := proxyEnv(cfg)
	if !requireHTTP(proxyURL) {
		return 1
	}
	if len(args) == 0 {
		args = []string{"--permission-mode", "bypassPermissions"}
	}
	return runAttached(exec.Command("claude", args...), vars)
}

// runAttached runs a child on this terminal and returns its exit code.
// Ctrl-C reaches the child directly, the parent only waits.
func runAttached(c *exec.Cmd, extraEnv []string) int {
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.Env = append(os.Environ(), extraEnv...)
	signal.Ignore(os.Interrupt)
	err := c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return exitCode(err)
}

func cmdLogs(n int) int {
	path := proxy.LogPath()
	f, err := proxy.OpenLog(false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "No safe log file: %s\n", path)
		return 1
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		fmt.Fprintf(os.Stderr, "No log file yet: %s\n", path)
		return 1
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	fmt.Println(strings.Join(lines, "\n"))
	return 0
}
