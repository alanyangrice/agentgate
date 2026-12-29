package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/core"
)

// place is one group of servers that one -cloud flag describes: the cloud
// they stand in, what a server there costs and how long it takes to start,
// and where its fake servers listen on this machine.
type place struct {
	name    core.CloudName
	cloud   autoscale.Cloud
	servers int
	// firstPort is the port of the group's first server. The next ones
	// follow.
	firstPort int
	// register is the gateways' addresses as seen from this cloud. Empty
	// means the addresses of -register.
	register []string
	// portShift is added to a server's own port to give the port the
	// gateways reach it on. It is not zero when a link stands between
	// the gateways and this cloud (cmd/link) and forwards that port.
	portShift int
}

const cloudUsage = "a cloud that servers can be started in, as name=aws,price=3.36,servers=2,first-port=9001; " +
	"also startup=3m (how long a server there takes to start, until one is timed), " +
	"register=URL (a gateway address as seen from there; repeat for more) and " +
	"port-shift=100 (the gateways reach a server on its own port plus this). " +
	"Repeat the flag for each cloud. Its servers are named after it: aws-1, aws-2"

// parsePlace reads the value of one -cloud flag.
func parsePlace(s string) (place, error) {
	var p place
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || v == "" {
			return place{}, fmt.Errorf("%q is not key=value", part)
		}
		if seen[k] && k != "register" {
			return place{}, fmt.Errorf("%s is given twice", k)
		}
		seen[k] = true
		var err error
		switch k {
		case "name":
			p.name, err = core.ParseCloudName(v)
		case "price":
			var dollars float64
			dollars, err = strconv.ParseFloat(v, 64)
			p.cloud.PricePerHour = autoscale.Dollars(dollars)
		case "startup":
			p.cloud.Startup, err = time.ParseDuration(v)
		case "servers":
			p.servers, err = strconv.Atoi(v)
		case "first-port":
			p.firstPort, err = strconv.Atoi(v)
		case "port-shift":
			p.portShift, err = strconv.Atoi(v)
		case "register":
			p.register = append(p.register, strings.TrimRight(v, "/"))
		default:
			err = fmt.Errorf("unknown key; the keys are name, price, startup, servers, first-port, register and port-shift")
		}
		if err != nil {
			return place{}, fmt.Errorf("%s: %w", k, err)
		}
	}
	switch {
	case p.name == "":
		return place{}, fmt.Errorf("a cloud needs a name, as in name=aws")
	case !(p.cloud.PricePerHour > 0):
		return place{}, fmt.Errorf("cloud %s needs what a server there costs for an hour, as in price=3.36", p.name)
	case p.cloud.Startup < 0:
		return place{}, fmt.Errorf("cloud %s: startup cannot be negative", p.name)
	case p.servers < 1:
		return place{}, fmt.Errorf("cloud %s needs how many servers it can run, as in servers=2", p.name)
	case p.firstPort < 1 || p.firstPort+p.servers-1+max(p.portShift, 0) > 65535 || p.firstPort+p.portShift < 1:
		return place{}, fmt.Errorf("cloud %s needs the port of its first server, as in first-port=9001, with every port between 1 and 65535", p.name)
	}
	return p, nil
}

// server is where one fake server of the pool listens and what it tells
// the gateways.
type server struct {
	cloud    core.CloudName
	port     int    // the port it listens on
	reached  int    // the port the gateways reach it on
	register string // the gateways it sends heartbeats to, separated by commas
}

// layout names every server of the pool. With no cloud there are most
// servers called fake-1, fake-2 and so on, as before clouds were known.
// With clouds each has its own servers, called after it.
func layout(places []place, most, firstPort int, register string) (map[core.ServerID]server, error) {
	out := map[core.ServerID]server{}
	if len(places) == 0 {
		for i := range most {
			out[core.ServerID(fmt.Sprintf("fake-%d", i+1))] = server{port: firstPort + i, reached: firstPort + i, register: register}
		}
		return out, nil
	}
	names, ports := map[core.CloudName]bool{}, map[int]core.ServerID{}
	for _, p := range places {
		if names[p.name] {
			return nil, fmt.Errorf("-cloud: %s is named twice", p.name)
		}
		names[p.name] = true
		to := register
		if len(p.register) > 0 {
			to = strings.Join(p.register, ",")
		}
		for i := range p.servers {
			id := core.ServerID(fmt.Sprintf("%s-%d", p.name, i+1))
			s := server{cloud: p.name, port: p.firstPort + i, reached: p.firstPort + i + p.portShift, register: to}
			for _, port := range []int{s.port, s.reached} {
				if other, taken := ports[port]; taken && other != id {
					return nil, fmt.Errorf("-cloud: %s and %s would both use port %d", other, id, port)
				}
				ports[port] = id
			}
			out[id] = s
		}
	}
	return out, nil
}
