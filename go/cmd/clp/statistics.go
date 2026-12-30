package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"proxai/internal/proxy"
)

func cmdStatistics(args []string) int {
	if len(args) == 1 && (args[0] == "enable" || args[0] == "disable") {
		if err := proxy.SetStatisticsEnabled(args[0] == "enable"); err != nil {
			return exitCode(err)
		}
		fmt.Println("Local statistics:", args[0]+"d", "(takes effect after daemon restart)")
		return 0
	}
	fs := flag.NewFlagSet("proxai stats", flag.ContinueOnError)
	days := fs.Int("days", 7, "UTC days, 1–30")
	raw := fs.Bool("json", false, "raw local records")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "Usage: proxai stats [-days N] [-json] | enable | disable")
		return 2
	}
	records, err := proxy.ReadStatistics(*days)
	if err != nil {
		return exitCode(err)
	}
	if *raw {
		if records == nil {
			records = []proxy.StatRecord{}
		}
		printJSON(records)
		return 0
	}
	fmt.Printf("Local statistics: %d UTC days (configured: %t; no external telemetry)\n", *days, proxy.StatisticsEnabled())
	if len(records) == 0 {
		fmt.Println("No recorded data yet.")
		return 0
	}
	type summary struct {
		attempt, success, activated, drops, checks, checkOK, skipped, pings int
		latency, setup                                                      int64
		rx, tx                                                              uint64
		peakRX, peakTX                                                      float64
	}
	sums := map[string]*summary{}
	var history []proxy.StatRecord
	var lost uint64
	for _, r := range records {
		if r.Kind == "overflow" {
			lost += r.Lost
		}
		if r.Route == "" {
			continue
		}
		name := r.Route + " (" + r.Transport + ")"
		s := sums[name]
		if s == nil {
			s = &summary{}
			sums[name] = s
		}
		switch r.Kind {
		case "attempt":
			if r.Result == "skipped" {
				s.skipped++
			} else {
				s.attempt++
				if r.Result == "ok" {
					s.success++
					s.setup += r.DurationMs
				}
			}
		case "activate":
			s.activated++
			history = append(history, r)
		case "drop":
			s.drops++
			history = append(history, r)
		case "disconnect":
			history = append(history, r)
		case "check", "watchdog":
			if r.Result == "skipped" {
				s.skipped++
			} else {
				s.checks++
				if r.Result == "ok" {
					s.checkOK++
				}
			}
		case "traffic":
			s.rx += r.ReadBytes
			s.tx += r.WrittenBytes
			if r.IntervalMs >= 1000 {
				s.peakRX = max(s.peakRX, float64(r.ReadBytes)*8/float64(r.IntervalMs)/1000)
				s.peakTX = max(s.peakTX, float64(r.WrittenBytes)*8/float64(r.IntervalMs)/1000)
			}
		}
		if r.PingMs > 0 && r.Result == "ok" {
			s.pings++
			s.latency += r.PingMs
		}
	}
	names := make([]string, 0, len(sums))
	for k := range sums {
		names = append(names, k)
	}
	sort.Strings(names)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ROUTE\tCONNECT OK/TRY\tACTIVATIONS/DROPS\tCHECK OK/TOTAL\tSKIPPED\tAVG SETUP ms\tAVG RTT ms\tDOWN/UP MiB\tPEAK OBSERVED Mb/s DOWN/UP")
	for _, name := range names {
		s := sums[name]
		rtt, setup := "—", "—"
		if s.success > 0 {
			setup = fmt.Sprintf("%.1f", float64(s.setup)/float64(s.success))
		}
		if s.pings > 0 {
			rtt = fmt.Sprintf("%.1f", float64(s.latency)/float64(s.pings))
		}
		fmt.Fprintf(w, "%s\t%d/%d\t%d/%d\t%d/%d\t%d\t%s\t%s\t%.2f/%.2f\t%.2f/%.2f\n", name, s.success, s.attempt, s.activated, s.drops, s.checkOK, s.checks, s.skipped, setup, rtt, float64(s.rx)/(1<<20), float64(s.tx)/(1<<20), s.peakRX, s.peakTX)
	}
	w.Flush()
	fmt.Println("Observed traffic is not a bandwidth speed test. Checks are samples, not uptime.")
	if lost > 0 {
		fmt.Printf("Records lost at collection limits: %d\n", lost)
	}
	if len(history) > 0 {
		fmt.Println("\nRecent route transitions:")
		for _, r := range history[max(0, len(history)-15):] {
			fmt.Printf("%s  %-10s %s (%s) %s\n", r.At.Local().Format(time.RFC3339), r.Kind, r.Route, r.Transport, r.Result)
		}
	}
	return 0
}
