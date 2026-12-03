package brief

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func runCmd(stdin []byte, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	out, err := c.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// PSCmdlines reads the command lines of the group leaders (pid == pgid)
// with ps. Groups whose leader is gone are left out.
func PSCmdlines(pgids []int) map[int]Cmdline {
	if len(pgids) == 0 {
		return nil
	}
	var ids []string
	for _, p := range pgids {
		ids = append(ids, strconv.Itoa(p))
	}
	list := strings.Join(ids, ",")
	read := func(field string) map[int]string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "ps", "-o", "pid=,"+field+"=", "-p", list).Output()
		if err != nil && len(out) == 0 {
			return nil
		}
		return parsePS(out)
	}
	comm, args := read("comm"), read("args")
	m := map[int]Cmdline{}
	for pid, c := range comm {
		m[pid] = Cmdline{Comm: c, Args: args[pid]}
	}
	return m
}

// parsePS parses "pid rest-of-line" lines.
func parsePS(out []byte) map[int]string {
	m := map[int]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		f := strings.TrimSpace(sc.Text())
		i := strings.IndexByte(f, ' ')
		if i < 0 {
			continue
		}
		pid, err := strconv.Atoi(f[:i])
		if err != nil {
			continue
		}
		m[pid] = strings.TrimSpace(f[i:])
	}
	return m
}
