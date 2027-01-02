package actor

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/zeebo/xxh3"
)

const pidSeparator = "/"

// responsePrefix is the kind under which short-lived request mailboxes are
// registered. See Response.
const responsePrefix = "response"

const (
	engineNamespace = "eventstream"
	routerNamespace = "router"
	streamNamespace = "stream"
)

// isResponse reports whether the PID refers to a short-lived request/response
// mailbox owned by a *Response.
func (pid *PID) isResponse() bool {
	return strings.HasPrefix(pid.ID, responsePrefix+pidSeparator)
}

// NewPID returns a new Process ID given an address and an id.
func NewPID(address, id string) *PID {
	p := &PID{
		Address:   address,
		ID:        id,
		Host:      hostFromAddress(address),
		ProcessID: strconv.Itoa(os.Getpid()),
		Kind:      kindFromID(id),
	}
	p.Uid = fmt.Sprintf("%s/%s/%s", p.Host, p.ID, p.ProcessID)
	return p
}

func (pid *PID) String() string {
	return pid.Address + pidSeparator + pid.ID
}

func kindFromID(id string) string {
	if i := strings.IndexByte(id, pidSeparator[0]); i >= 0 {
		return id[:i]
	}
	return ""
}

func hostFromAddress(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err == nil {
		return host
	}
	return address
}

func isReservedNamespace(kind string) bool {
	switch kind {
	case responsePrefix, engineNamespace, routerNamespace:
		return true
	default:
		return kind == streamNamespace || strings.HasPrefix(kind, streamNamespace+pidSeparator)
	}
}

func isProcessIdentity(uid string) bool {
	return strings.Count(uid, pidSeparator) >= 4
}

func (pid *PID) Equals(other *PID) bool {
	if pid == nil || other == nil {
		return pid == other
	}
	return pid.Address == other.Address && pid.ID == other.ID
}

func (pid *PID) Child(id string) *PID {
	childID := pid.ID + pidSeparator + id
	return NewPID(pid.Address, childID)
}

func (pid *PID) LookupKey() uint64 {
	key := []byte(pid.Address)
	key = append(key, pid.ID...)
	key = append(key, pid.Uid...)
	key = append(key, pid.Host...)
	key = append(key, pid.ProcessID...)
	key = append(key, pid.Kind...)
	return xxh3.Hash(key)
}
