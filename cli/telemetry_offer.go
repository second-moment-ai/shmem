package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mattn/go-isatty"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

// maybeOfferTelemetry puts the opt-in question once, to a person, after
// a `shmem ask` that answered: the moment shmem has just been useful.
// Agents ask their user the same question through the MCP server (see
// ClaimAgentOffer); whichever answer comes first is the one kept.
//
// Three rules it must not break. It only runs for a person: no agent
// made the call (callerAgent is caller.CLI), and stdin and out are a
// terminal. An agent's or a script's ask has nobody to answer, and a
// question nobody sees is not consent; an agent whose shell runs in a
// pseudo-terminal would otherwise hang on the prompt or answer it
// itself. It only runs if the user has never answered, in either
// direction. And the default is no — an opt-in prompt whose empty
// answer means yes is an opt-out prompt wearing a costume.
func maybeOfferTelemetry(callerAgent string, stdin io.Reader, out io.Writer) {
	if !offerTelemetryTo(callerAgent, isTerminal(stdin), isTerminal(out)) || telemetry.Chosen() {
		return
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "One ask: shmem doesn't report any usage back to us unless you say so.")
	fmt.Fprintln(out, "If you turn it on, once a day it sends how many facts you have, how")
	fmt.Fprintln(out, "often you read them, and which model you use — never their content,")
	fmt.Fprintln(out, "your queries, or anything identifying you.")
	fmt.Fprintf(out, "  Details: %s\n", telemetryDocsURL)
	fmt.Fprint(out, "\nTurn on anonymous usage reporting? [y/N]: ")

	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil {
		return
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "y") {
		if err := telemetry.Decline(); err != nil {
			fmt.Fprintf(out, "Left off, but couldn't save that (%v), so shmem may ask again.\n", err)
			return
		}
		fmt.Fprintln(out, "Left off. Change your mind any time: shmem admin telemetry on")
		return
	}
	if err := telemetry.Enable(); err != nil {
		fmt.Fprintf(out, "Couldn't save that setting (%v) — leaving it off.\n", err)
		return
	}
	fmt.Fprintln(out, "Thank you. Turn it back off any time: shmem admin telemetry off")
}

// offerTelemetryTo reports whether a `shmem ask` may put the opt-in
// question: only to a person at a terminal, never to an agent, even one
// whose shell gives it a terminal.
func offerTelemetryTo(callerAgent string, stdinTTY, outTTY bool) bool {
	return callerAgent == caller.CLI && stdinTTY && outTTY
}

func isTerminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && isatty.IsTerminal(f.Fd())
}
