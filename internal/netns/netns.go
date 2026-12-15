package netns

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"dsvs/internal/core"
	"dsvs/internal/fdpass"
)

// outLink is the name of the way-out interface, as seen from inside the private network.
const outLink = "out0"

const (
	// CtlEnv carries the control socket's path. Its presence tells the binary it is the supervisor,
	// already in its namespace: it is the only switch between the two roles.
	CtlEnv = "DSVS_NETNS_CTL"

	// GateEnv carries what the gatekeeper carries across its own exec. Its presence tells the new
	// image it takes over a private network already up instead of setting one up.
	GateEnv = "DSVS_NETNS_GATE"

	// Unreachable is the code by which the supervisor says it could not set up the private network.
	// The gatekeeper then falls back to loopback mode, keeping the reason.
	Unreachable = 78
)

// Gate plays the gatekeeper's role: it sets up the control socket, re-executes the binary in a user
// and network namespace, serves its requests, and returns the supervisor's exit code. An error says
// the namespace is out of reach — it is up to the caller to fall back to loopback.
//
// boxed says whether the session runs in the systemd box, and this single question decides two
// things: Pdeathsig on the supervisor, and the right to move to the binary on disk. The two exclude
// each other — Pdeathsig fires at the parent's exec, measured, and would kill the supervisor.
func Gate(boxed bool) (int, error) {
	if passed, inherited := os.LookupEnv(GateEnv); inherited {
		return resume(passed, boxed)
	}

	dir, err := os.MkdirTemp("", "dsvs-")
	if err != nil {
		return 0, err
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "ctl"))
	if err != nil {
		os.RemoveAll(dir)
		return 0, err
	}

	child := exec.Command("/proc/self/exe", os.Args[1:]...)
	child.Env = append(os.Environ(), CtlEnv+"="+listener.Addr().String())
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  unix.CLONE_NEWUSER | unix.CLONE_NEWNET | unix.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	if !boxed {
		child.SysProcAttr.Pdeathsig = syscall.SIGKILL
	}
	if err := child.Start(); err != nil {
		listener.Close()
		os.RemoveAll(dir)
		return 0, err
	}
	return (&gatekeeper{listener: listener, child: child.Process, boxed: boxed}).hold()
}

// resume takes the private network back after the gatekeeper moved to the binary on disk. Nothing
// is set up again on the kernel side — the TUN, the addresses and the control socket crossed the
// exec — and only the way-out stack, which lived in the old image, reconnects to the same
// descriptor. The resolver re-reads the machine's servers: the least one can do for a fresh one.
//
// Failing here does not mean the namespace is out of reach: it is up, and the supervisor with it.
// Returning an error would make the caller fall back to loopback and open a second session on top
// of the first — the gatekeeper therefore tells the reason and leaves, the box taking the rest
// down.
func resume(passed string, boxed bool) (int, error) {
	os.Unsetenv(GateEnv)
	c, err := parseCrossing(passed)
	if err != nil {
		return lost(err)
	}
	// net.FileListener duplicates the descriptor: the one that crossed over is of no further use.
	// It is released through its *os.File, sole owner of the number — closing the number on the
	// side would let the File's finalizer close it again at the first GC, when the supervisor's
	// pidfd has taken it.
	ctl := os.NewFile(uintptr(c.listen), "ctl")
	listener, err := net.FileListener(ctl)
	ctl.Close()
	if err != nil {
		return lost(err)
	}
	private, resolver = c.subnet, forwardTo(nameservers())
	if err := relay(c.tun); err != nil {
		return lost(err)
	}
	child, err := os.FindProcess(c.pid)
	if err != nil {
		return lost(err)
	}
	return (&gatekeeper{listener: listener, child: child, boxed: boxed}).hold()
}

func lost(err error) (int, error) {
	fmt.Fprintf(os.Stderr, "the gatekeeper cannot take the private network back: %v\n", err)
	return 1, nil
}

// gatekeeper is what the gatekeeper process holds: the control socket, the supervisor it waits for,
// and the box. The way out is in the package's variables — there is only one.
type gatekeeper struct {
	listener net.Listener
	child    *os.Process
	boxed    bool
}

// hold serves the supervisor until its death and returns its exit code. The control socket's
// directory leaves with the gatekeeper's last image: an exec runs no defer, so it is always the one
// that really waits for the supervisor that cleans up.
func (g *gatekeeper) hold() (int, error) {
	defer os.RemoveAll(filepath.Dir(g.listener.Addr().String()))
	defer g.listener.Close()

	// The terminal belongs to the supervisor: ctrl+c is a key for it, not a signal for the
	// gatekeeper. A deliberate stop, though, must get through: it is relayed and waited for.
	signal.Ignore(os.Interrupt)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for sig := range stop {
			_ = g.child.Signal(sig)
		}
	}()
	go g.answer()

	state, err := g.child.Wait()
	if err != nil {
		return 0, err
	}
	return state.ExitCode(), nil
}

// answer serves the supervisor's requests until the socket closes: one per connection, which avoids
// any interleaving.
func (g *gatekeeper) answer() {
	for {
		conn, err := g.listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			// The request is read by recvmsg: an ordinary read would drop the descriptor that comes
			// with it, and the TUN arrives that way.
			request, fds, err := fdpass.Recv(conn.(*net.UnixConn))
			if err != nil {
				return
			}
			if err := g.grant(conn.(*net.UnixConn), request, fds); err != nil {
				fmt.Fprintf(conn, "err %v\n", err)
			}
		}()
	}
}

// grant carries out a request in the normal world. The supervisor can only ask for the connection
// of its way out, whose descriptor it gives, for a way to follow it, a way to follow the
// interfaces, and the move to the binary on disk. Nothing else crosses.
func (g *gatekeeper) grant(conn *net.UnixConn, request string, fds []int) error {
	verb, rest, _ := strings.Cut(request, " ")
	switch verb {
	case "tun":
		if len(fds) != 1 {
			return errors.New("no TUN descriptor in the request")
		}
		subnet, err := netip.ParsePrefix(rest)
		if err != nil {
			return fmt.Errorf("unreadable subnet %q", rest)
		}
		private = subnet
		resolver = forwardTo(nameservers())
		if err := relay(fds[0]); err != nil {
			return err
		}
		_, err = fmt.Fprintln(conn, "ok")
		return err
	case "watch":
		// The connection stays open: the gatekeeper writes on it what goes out, until the
		// supervisor leaves.
		return watchers.hold(conn)
	case "links":
		// Like watch: the connection stays open, and each value is written on it as long as the
		// supervisor listens. One subscription per connection, without shared state.
		return tellLinks(conn)
	case "reload":
		if !g.boxed {
			return errors.New("no systemd box: the gatekeeper keeps its binary, or the supervisor would die of its exec")
		}
		if tun < 0 {
			return errors.New("the outbound is not wired yet")
		}
		if _, err := fmt.Fprintln(conn, "ok"); err != nil {
			return err
		}
		return g.renew()
	}
	return fmt.Errorf("unknown request %q", verb)
}

// renew moves the gatekeeper to the binary on disk: it execs itself, like the supervisor, and
// therefore keeps its PID — its systemd unit, its cgroup and its child see nothing happen. The
// binary is not tried out here: the supervisor just did it for this path, and doing it again would
// say nothing more. What drops at the exec: the outgoing connections in flight, and the Watch
// connection.
func (g *gatekeeper) renew() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	listen, err := fdpass.Number(g.listener.(*net.UnixListener))
	if err != nil {
		return err
	}
	c := crossing{tun: tun, listen: listen, pid: g.child.Pid, subnet: private}
	// What is not named here closes on exec: the old image's way-out stack opens descriptors it
	// does not declare, and they would pile up from one handover to the next.
	if err := fdpass.Alone(syscall.Stdin, syscall.Stdout, syscall.Stderr, c.tun, c.listen); err != nil {
		return err
	}
	err = syscall.Exec(exe, os.Args, append(os.Environ(), GateEnv+"="+c.String()))
	// The exec failed, and the gatekeeper carries on as is: what was to cross over gets its
	// FD_CLOEXEC back, otherwise the next supervisor launched would inherit the TUN and the control
	// socket.
	_ = fdpass.Crossing(false, c.tun, c.listen)
	return err
}

// crossing says what the gatekeeper carries across its exec, and it is the only place that says it:
// the way-out TUN, the control socket, the subnet and the supervisor to wait for. Four fields fit
// in an environment variable, and an in-memory manifest would cost one more descriptor for the same
// content.
type crossing struct {
	tun    int
	listen int
	pid    int
	subnet netip.Prefix
}

func (c crossing) String() string {
	return fmt.Sprintf("%d,%d,%d,%s", c.tun, c.listen, c.pid, c.subnet)
}

func parseCrossing(text string) (crossing, error) {
	var c crossing
	var subnet string
	if n, err := fmt.Sscanf(text, "%d,%d,%d,%s", &c.tun, &c.listen, &c.pid, &subnet); n != 4 {
		return c, fmt.Errorf("%s=%q is not tun,ctl,pid,subnet: %w", GateEnv, text, err)
	}
	prefix, err := netip.ParsePrefix(subnet)
	if err != nil {
		return c, fmt.Errorf("%s=%q: %w", GateEnv, text, err)
	}
	c.subnet = prefix
	return c, nil
}

// Virtual is the private network as the supervisor sees it: each app has its address there, and the
// public ports come from the gatekeeper.
type Virtual struct {
	ctl      string
	subnet   netip.Prefix
	warnings []string

	// mu guards the address plan, which grows during the session: an app declared by a reload takes
	// the next address. An assigned address is never taken back — the table also says what an app
	// had, and the subnet holds more than enough.
	mu  sync.Mutex
	lo  netlink.Link
	ips map[string]string
}

// Join sets up the private network — lo up, one address per app — and returns the network the
// session consumes. To be called only inside the namespace, that is when CtlEnv is there.
func Join(ctl string, apps []string, subnet netip.Prefix) (*Virtual, error) {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return nil, fmt.Errorf("lo not found: %w", err)
	}
	if err := netlink.LinkSetUp(lo); err != nil {
		return nil, fmt.Errorf("lo does not come up: %w", err)
	}

	v := &Virtual{ctl: ctl, subnet: subnet, lo: lo, ips: map[string]string{}}
	for _, name := range apps {
		if _, err := v.reserve(name); err != nil {
			return nil, err
		}
	}

	// The way out: a TUN whose other end the gatekeeper holds, and the default route that leads to
	// it. As long as it is not connected, nothing can leave the private network.
	if err := v.wire(); err != nil {
		return nil, err
	}
	if err := ownRoot(filepath.Dir(ctl)); err != nil {
		v.warnings = append(v.warnings, fmt.Sprintf("!! root of the private network: %v", err))
	}
	// DNS goes through the same way out, provided the apps look for it inside. Without this mount,
	// they keep the machine's resolv.conf: it works if it carries an address reachable from
	// outside, not if it points to a local resolver.
	if err := privateResolv(filepath.Dir(ctl), v.resolverAddr()); err != nil {
		v.warnings = append(v.warnings, fmt.Sprintf("!! resolv.conf of the private network: %v", err))
	}
	return v, nil
}

// Rejoin takes back the private network of a session that just handed over. It is already set up,
// and in the kernel: lo up, one address per app on lo, the way out connected and its TUN at the
// gatekeeper's. Nothing is therefore to be set up again — wire() would add the gatekeeper's address
// again and reopen the TUN — and only the app → address table comes back, through the manifest.
func Rejoin(ctl string, subnet netip.Prefix, ips map[string]string) (*Virtual, error) {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return nil, fmt.Errorf("lo not found: %w", err)
	}
	plan := map[string]string{}
	maps.Copy(plan, ips)
	return &Virtual{ctl: ctl, subnet: subnet, lo: lo, ips: plan}, nil
}

// Plan returns the app → address table: it is the only link a handover has to carry across, and it
// is what keeps for each app the address it had.
func (v *Virtual) Plan() map[string]string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return maps.Clone(v.ips)
}

// gateway is the gatekeeper's address as seen from inside: the one it gives to the way-out
// interface.
func (v *Virtual) gateway() netip.Addr { return v.subnet.Addr().Next() }

// resolverAddr is the address where the apps look for their DNS: the last usable one of the subnet,
// that of no interface. That is what matters — an address local to the namespace would be delivered
// on the spot, whereas the query must go up into the TUN.
func (v *Virtual) resolverAddr() netip.Addr { return resolverAddr(v.subnet) }

func resolverAddr(subnet netip.Prefix) netip.Addr {
	base := subnet.Masked().Addr().As4()
	last := binary.BigEndian.Uint32(base[:]) + uint32(1)<<(32-subnet.Bits()) - 2
	var bytes [4]byte
	binary.BigEndian.PutUint32(bytes[:], last)
	return netip.AddrFrom4(bytes)
}

// Warnings says what could not be set up without preventing the session for all that: the network's
// log collects them at start.
func (v *Virtual) Warnings() []string { return v.warnings }

// wire creates the way-out interface, sends there everything that does not stay home, and gives its
// descriptor to the gatekeeper. The gatekeeper reads it, from the normal world: a descriptor stays
// attached to the namespace it was born in, which is the whole trick.
func (v *Virtual) wire() error {
	out, err := openTUN(outLink)
	if err != nil {
		return err
	}
	defer out.Close()

	link, err := netlink.LinkByName(outLink)
	if err != nil {
		return fmt.Errorf("%s not found: %w", outLink, err)
	}
	// The interface takes the subnet's first address, with its mask: the apps keep priority on
	// their own, which they carry as /32, and everything else goes through here.
	gateway := netip.PrefixFrom(v.gateway(), v.subnet.Bits())
	addr, err := netlink.ParseAddr(gateway.String())
	if err != nil {
		return err
	}
	if err := netlink.AddrAdd(link, addr); err != nil {
		return fmt.Errorf("%s refused on %s: %w", gateway, outLink, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("%s does not come up: %w", outLink, err)
	}
	if err := netlink.RouteAdd(&netlink.Route{
		LinkIndex: link.Attrs().Index,
		Scope:     netlink.SCOPE_LINK,
		Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
	}); err != nil {
		return fmt.Errorf("outbound route: %w", err)
	}

	return v.ask("tun "+v.subnet.String(), int(out.Fd()))
}

// Renew moves the gatekeeper to the binary on disk, before the session does the same. It keeps its
// PID, its TUN and its control socket: there is nothing to set up again on this side, and the Watch
// connection, which drops at its exec, reopens with the session's new image.
func (v *Virtual) Renew() error { return v.ask("reload") }

// ask carries a request to the gatekeeper and returns what it says about it. The attached
// descriptors travel with it: that is how the TUN gets across.
func (v *Virtual) ask(request string, fds ...int) error {
	conn, err := net.Dial("unix", v.ctl)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := fdpass.Send(conn.(*net.UnixConn), request, fds...); err != nil {
		return err
	}
	answer, _, err := fdpass.Recv(conn.(*net.UnixConn))
	if err != nil {
		return err
	}
	if answer != "ok" {
		return errors.New(strings.TrimPrefix(answer, "err "))
	}
	return nil
}

// Watch follows what leaves the private network: the gatekeeper tells, the supervisor logs. The
// connection stays open until the end of the session.
func (v *Virtual) Watch(line func(string)) {
	conn, err := net.Dial("unix", v.ctl)
	if err != nil {
		return
	}
	defer conn.Close()
	if _, err := fmt.Fprintln(conn, "watch"); err != nil {
		return
	}
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line(scanner.Text())
	}
}

// openTUN opens a tunnel interface in the namespace: the packets that enter it come out in the
// clear in the descriptor, without a protocol header.
func openTUN(name string) (*os.File, error) {
	file, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("no tunnel possible: %w", err)
	}
	request, err := unix.NewIfreq(name)
	if err != nil {
		return nil, err
	}
	request.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(int(file.Fd()), unix.TUNSETIFF, request); err != nil {
		file.Close()
		return nil, fmt.Errorf("creating %s: %w", name, err)
	}
	return file, nil
}

// nth returns the plan's n-th address, n counting from zero: the subnet's first stays with the
// gatekeeper, for the way-out route, and the last usable one with the resolver. Two sessions of the
// same configuration therefore give the same address plan.
func nth(subnet netip.Prefix, n int) (netip.Addr, error) {
	addr := subnet.Masked().Addr().Next()
	for range n + 1 {
		addr = addr.Next()
	}
	if !subnet.Contains(addr) || addr == resolverAddr(subnet) {
		return netip.Addr{}, fmt.Errorf("%s does not hold %d apps", subnet, n+1)
	}
	return addr, nil
}

// Assign gives the app its virtual address and a free port on it. Two apps can therefore carry the
// same port number without getting in each other's way. An app the network does not know is an app
// a reload just declared: it takes the plan's next address.
func (v *Virtual) Assign(app string) (core.Endpoint, error) {
	ip, err := v.reserve(app)
	if err != nil {
		return core.Endpoint{}, err
	}
	port, err := core.FreePort(ip)
	return core.Endpoint{IP: ip, Port: port}, err
}

// reserve returns the app's address, giving it one if it has none yet: it is the only place where
// the plan grows, and where an address arrives on lo.
func (v *Virtual) reserve(app string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if ip, known := v.ips[app]; known {
		return ip, nil
	}
	addr, err := nth(v.subnet, len(v.ips))
	if err != nil {
		return "", err
	}
	ip := addr.String()
	if err := give(v.lo, ip); err != nil {
		return "", err
	}
	v.ips[app] = ip
	return ip, nil
}

// Dial reaches an app from the namespace, where the proxy runs: an ordinary local connection.
func (v *Virtual) Dial(ctx context.Context, ep core.Endpoint) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", ep.String())
}

func (v *Virtual) Mode() core.Mode {
	return core.Mode{
		Name:     "netns",
		Detail:   v.subnet.String() + ", one address per app",
		Isolated: true,
	}
}

func give(link netlink.Link, ip string) error {
	// Each app takes its address as /32: the rest of the subnet stays routable elsewhere, which the
	// transparent way out will need.
	addr, err := netlink.ParseAddr(ip + "/32")
	if err != nil {
		return err
	}
	if err := netlink.AddrAdd(link, addr); err != nil {
		return fmt.Errorf("%s refused: %w", ip, err)
	}
	return nil
}
