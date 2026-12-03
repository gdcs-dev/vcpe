package hwsim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

// orphanReclaimScript deletes hwsim radios that sit in the machine's root
// network namespace under a vCPE manager name but that the manager no longer
// tracks. The manager refuses to release such radios (`not_managed`) and they
// keep the name the next deployment derives, so attaching it fails.
//
// A radio leaks this way when the manager releases it while it is hidden in a
// container network namespace that is dying but not yet freed: the manager
// cannot see the radio, reports it already absent and drops its record, and
// the kernel returns the PHY, with every interface on it, to the root
// namespace once the namespace is finally freed (which can take minutes).
//
// The script holds the manager's operation lock and reads its registry under
// it, so it never touches a radio that an in-flight `ensure` has recorded. It
// only sees and deletes PHYs in the root namespace, never one inside a
// container. Arguments are the radio names to reclaim; it prints
// {"reclaimed": [...]}.
const orphanReclaimScript = `import fcntl, json, os, socket, struct, sys
LOCK = '/run/lock/vcpe-hwsim.lock'
STATE = '/run/vcpe-hwsim/state.json'
NETLINK_GENERIC = 16
GENL_ID_CTRL = 0x10
CTRL_CMD_GETFAMILY = 3
CTRL_ATTR_FAMILY_ID = 1
CTRL_ATTR_FAMILY_NAME = 2
HWSIM_CMD_DEL_RADIO = 5
HWSIM_ATTR_RADIO_NAME = 17
NLMSG_ERROR = 2
NLM_F_REQUEST = 1
NLM_F_ACK = 4

def attribute(kind, data):
    length = 4 + len(data)
    return struct.pack('HH', length, kind) + data + b'\0' * ((4 - length % 4) % 4)

def attributes(body):
    offset = 0
    while offset + 4 <= len(body):
        length, kind = struct.unpack_from('HH', body, offset)
        if length < 4:
            break
        yield kind & 0x3fff, body[offset + 4:offset + length]
        offset += (length + 3) & ~3

def request(channel, family, command, payload, sequence):
    body = struct.pack('BBH', command, 1, 0) + payload
    channel.send(struct.pack('IHHII', 16 + len(body), family, NLM_F_REQUEST | NLM_F_ACK, sequence, 0) + body)
    replies = []
    while True:
        data = channel.recv(65536)
        offset = 0
        while offset + 16 <= len(data):
            length, kind, _, _, _ = struct.unpack_from('IHHII', data, offset)
            message = data[offset + 16:offset + length]
            if kind == NLMSG_ERROR:
                code = struct.unpack_from('i', message)[0]
                if code:
                    raise OSError(-code, os.strerror(-code))
                return replies
            replies.append(message)
            offset += (length + 3) & ~3

def hwsim_phy(name):
    path = '/sys/class/ieee80211/' + name
    return os.path.isdir(path) and '/mac80211_hwsim/' in os.path.realpath(path + '/device')

names = sys.argv[1:]
reclaimed = []
os.makedirs(os.path.dirname(LOCK), exist_ok=True)
lock = os.open(LOCK, os.O_RDWR | os.O_CREAT, 0o600)
fcntl.flock(lock, fcntl.LOCK_EX)
try:
    try:
        with open(STATE) as registry:
            tracked = set((json.load(registry).get('radios') or {}).keys())
    except FileNotFoundError:
        tracked = set()
    orphans = [name for name in names if name not in tracked and hwsim_phy(name)]
    if orphans:
        with socket.socket(socket.AF_NETLINK, socket.SOCK_RAW, NETLINK_GENERIC) as channel:
            channel.settimeout(10)
            family = None
            for reply in request(channel, GENL_ID_CTRL, CTRL_CMD_GETFAMILY, attribute(CTRL_ATTR_FAMILY_NAME, b'MAC80211_HWSIM\0'), 1):
                for kind, value in attributes(reply[4:]):
                    if kind == CTRL_ATTR_FAMILY_ID:
                        family = struct.unpack_from('H', value)[0]
            if family is None:
                raise RuntimeError('MAC80211_HWSIM generic netlink family not found')
            for sequence, name in enumerate(orphans, start=2):
                try:
                    request(channel, family, HWSIM_CMD_DEL_RADIO, attribute(HWSIM_ATTR_RADIO_NAME, name.encode() + b'\0'), sequence)
                except OSError as error:
                    if error.errno != 19:
                        raise RuntimeError('delete radio %s: %s' % (name, error))
                    continue
                reclaimed.append(name)
finally:
    fcntl.flock(lock, fcntl.LOCK_UN)
    os.close(lock)
print(json.dumps({'reclaimed': reclaimed}))
`

// orphanNamePattern matches the PHY names the control plane derives for its
// radios (plan.RadioManagerName); nothing else is ever reclaimed.
var orphanNamePattern = regexp.MustCompile(`^vcpe-[0-9a-f]{1,58}$`)

type scriptRunner func(ctx context.Context, input []byte, name string, args ...string) (CommandResult, error)

// OrphanReclaimer deletes untracked vCPE radios from the machine's root
// network namespace. It runs beside the manager, not through it, because the
// manager only acts on radios in its registry.
type OrphanReclaimer struct {
	command string
	prefix  []string
	run     scriptRunner
}

func NewOrphanReclaimer() (*OrphanReclaimer, error) {
	return newOrphanReclaimer(runtime.GOOS, os.Geteuid(), runScript)
}

func newOrphanReclaimer(goos string, euid int, run scriptRunner) (*OrphanReclaimer, error) {
	if run == nil {
		return nil, fmt.Errorf("orphan radio reclaim runner is not configured")
	}
	switch goos {
	case "darwin":
		return &OrphanReclaimer{command: "podman", prefix: []string{"machine", "ssh", "--", "sudo", "-n", "python3", "-"}, run: run}, nil
	case "linux":
		if euid != 0 {
			return nil, fmt.Errorf("reclaiming orphaned wireless radios on Linux requires root privileges")
		}
		return &OrphanReclaimer{command: "python3", prefix: []string{"-"}, run: run}, nil
	default:
		return nil, fmt.Errorf("wireless radio attachments are not supported on %s", goos)
	}
}

// Reclaim deletes each named radio that is in the machine's root namespace
// and untracked by the manager, and returns the names it deleted. Names that
// are tracked, absent, or inside another namespace are left alone.
func (r *OrphanReclaimer) Reclaim(ctx context.Context, names []string) ([]string, error) {
	if r == nil || r.run == nil || r.command == "" {
		return nil, fmt.Errorf("orphan radio reclaim is not configured")
	}
	requested := make(map[string]struct{}, len(names))
	for _, name := range names {
		if !orphanNamePattern.MatchString(name) {
			return nil, fmt.Errorf("refusing to reclaim radio %q: not a vCPE radio name", name)
		}
		requested[name] = struct{}{}
	}
	if len(requested) == 0 {
		return nil, nil
	}
	sorted := make([]string, 0, len(requested))
	for name := range requested {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	args := append(append([]string(nil), r.prefix...), sorted...)
	result, err := r.run(ctx, []byte(orphanReclaimScript), r.command, args...)
	if err != nil {
		return nil, fmt.Errorf("reclaim orphaned radios: %w", err)
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("reclaim orphaned radios: exit %d: %s", result.ExitCode, strings.TrimSpace(string(result.Stderr)))
	}
	var response struct {
		Reclaimed []string `json:"reclaimed"`
	}
	decoder := json.NewDecoder(bytes.NewReader(result.Stdout))
	if err := decoder.Decode(&response); err != nil {
		return nil, fmt.Errorf("decode orphan reclaim response: %w (%s)", err, strings.TrimSpace(string(result.Stderr)))
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode orphan reclaim response: expected one JSON document")
	}
	for _, name := range response.Reclaimed {
		if _, ok := requested[name]; !ok {
			return nil, fmt.Errorf("orphan reclaim reported unrequested radio %q", name)
		}
	}
	return response.Reclaimed, nil
}

func runScript(ctx context.Context, input []byte, name string, args ...string) (CommandResult, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	result := CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if err == nil {
		return result, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	return result, err
}
