package routeros

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"statferry/internal/telemetry"
)

var ethernetItemID = regexp.MustCompile(`^\*[0-9A-Fa-f]+$`)

// observePhysicalLinks measures mapped links and the resolved WAN in one monitor command.
func (s session) observePhysicalLinks(interfaces []telemetry.Interface, sources []string, wanSource string, reportMedia bool, ports []PhysicalPort) {
	if len(sources) == 0 && wanSource == "" {
		return
	}
	if ports == nil {
		var err error
		ports, err = s.ethernetInventory("=.proplist=.id,name,default-name,running,disabled")
		if err != nil {
			return
		}
	}
	selected := make(map[string]PhysicalPort)
	var ids []string
	projection := "=.proplist=name,status,rate,full-duplex"
	for _, port := range ports {
		if port.LinkState != "up" || port.IdentityAmbiguous || !ethernetItemID.MatchString(port.id) {
			continue
		}
		sfpWAN := port.Name == wanSource && port.wanMedia() == telemetry.PortMediaSFPPlus
		if !sfpWAN && !(reportMedia && port.Name == wanSource) && !slices.Contains(sources, port.Name) {
			continue
		}
		if (sfpWAN || (wanSource == "" && reportMedia)) && !strings.Contains(projection, "sfp-module-present") {
			projection += ",sfp-module-present,sfp-rx-power,sfp-tx-power,sfp-temperature,sfp-vendor-name"
		}
		selected[port.Name] = port
		ids = append(ids, port.id)
	}
	if len(ids) == 0 {
		return
	}
	if err := writeSentence(s.conn, "/interface/ethernet/monitor", "=numbers="+strings.Join(ids, ","), "=once=", projection); err != nil {
		return
	}
	type linkObservation struct {
		speedMbps uint32
		duplex    telemetry.LinkDuplex
		up        bool
		sfp       *telemetry.SFPObservation
	}
	links := make(map[string]linkObservation)
	err := s.readRows(func(fields map[string]string) {
		name := fields["name"]
		port, ok := selected[name]
		if !ok {
			return
		}
		if _, duplicate := links[name]; duplicate || fields["status"] != "link-ok" {
			links[name] = linkObservation{}
			return
		}
		link := linkObservation{up: true, speedMbps: parseLinkSpeedMbps(fields["rate"])}
		switch fields["full-duplex"] {
		case "true":
			link.duplex = telemetry.DuplexFull
		case "false":
			link.duplex = telemetry.DuplexHalf
		}
		if (name == wanSource || (wanSource == "" && reportMedia)) && port.wanMedia() == telemetry.PortMediaSFPPlus {
			link.sfp = sfpObservation(fields)
		}
		links[name] = link
	})
	if err != nil {
		return
	}
	for i := range interfaces {
		iface := &interfaces[i]
		link := links[iface.Name]
		if iface.LinkState != telemetry.LinkUp || !link.up {
			continue
		}
		iface.LinkSpeedMbps = link.speedMbps
		iface.LinkDuplex = link.duplex
		if iface.Name == wanSource {
			media := selected[iface.Name].wanMedia()
			if reportMedia || media == telemetry.PortMediaSFPPlus {
				iface.WANMedia = media
			}
		}
		iface.SFP = link.sfp
	}
}

func parseLinkSpeedMbps(rate string) uint32 {
	if value, ok := strings.CutSuffix(rate, "Mbps"); ok {
		mbps, _ := strconv.ParseUint(value, 10, 32)
		if mbps <= 400_000 {
			return uint32(mbps)
		}
	}
	if value, ok := strings.CutSuffix(rate, "Gbps"); ok {
		gbps, err := strconv.ParseFloat(value, 64)
		if err == nil && gbps > 0 && gbps <= 400 && float64(uint32(gbps*1000)) == gbps*1000 {
			return uint32(gbps * 1000)
		}
	}
	return 0
}
