package internal

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

// localNetworkSignature captures interface state so a Wi-Fi/VPN/Ethernet
// switch can wake the connector instead of waiting for the TCP stack to time
// out. Addresses are sorted to avoid reporting map/order churn as a change.
func localNetworkSignature() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "interfaces_error:" + err.Error()
	}
	lines := make([]string, 0, len(interfaces))
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		values := make([]string, 0, len(addrs))
		for _, addr := range addrs {
			values = append(values, addr.String())
		}
		sort.Strings(values)
		lines = append(lines, fmt.Sprintf("%s|%s|%s", iface.Name, iface.Flags.String(), strings.Join(values, ",")))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func watchNetworkChanges(ctx context.Context, interval time.Duration, signature func() string) <-chan struct{} {
	if interval <= 0 {
		interval = 3 * time.Second
	}
	changes := make(chan struct{}, 1)
	go func() {
		previous := signature()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				current := signature()
				if current == previous {
					continue
				}
				previous = current
				select {
				case changes <- struct{}{}:
				default:
				}
			}
		}
	}()
	return changes
}
