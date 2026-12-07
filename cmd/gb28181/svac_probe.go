package main

// svac-probe turns a tcpdump capture into a sanitized, shareable summary:
// RTP flows, codec (including SVAC's 0x80/0x9B stream types), timestamp
// continuity and GB35114 negotiation markers. No IP address, payload byte,
// certificate, device ID or credential ever reaches stdout — the output is
// safe to paste into a public issue when asking for interop help.

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/mickeyzzc/gb28181-go/probe"
)

func runSVACProbe(args []string) {
	fs := flag.NewFlagSet("svac-probe", flag.ContinueOnError)
	path := fs.String("pcap", "", "classic pcap file from tcpdump -w (pcapng is not supported)")
	asJSON := fs.Bool("json", false, "print the sanitized report as JSON")
	if err := fs.Parse(args); err != nil {
		return
	}
	if *path == "" {
		fmt.Fprintln(os.Stderr, "gb28181 svac-probe: -pcap is required (use 'tcpdump -w capture.pcap' and keep it in tmp/)")
		return
	}
	data, err := os.ReadFile(*path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gb28181 svac-probe: read %s: %v\n", *path, err)
		return
	}
	rep, err := probe.ParseFile(data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gb28181 svac-probe: %v\n", err)
		return
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(os.Stderr, "gb28181 svac-probe: encode report: %v\n", err)
		}
		return
	}
	fmt.Print(rep.String())
}
