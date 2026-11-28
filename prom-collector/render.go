package main

import (
	"fmt"
	"io"
	"strings"
)

// escapeLabelValue escapes a Prometheus label value per the text exposition
// format: backslash, double quote and newline.
func escapeLabelValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return v
}

func writeMetric(w io.Writer, help, typ, name string, labels []string, value uint64) {
	fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	fmt.Fprintf(w, "# TYPE %s %s\n", name, typ)
	if len(labels) > 0 {
		fmt.Fprintf(w, "%s{%s} %d\n", name, strings.Join(labels, ","), value)
	} else {
		fmt.Fprintf(w, "%s %d\n", name, value)
	}
}

func renderMetrics(w io.Writer, s Summary) {
	node := fmt.Sprintf("node=\"%s\"", escapeLabelValue(s.Node.NodeName))
	writeMetric(w, "CPU usage of the node in nanocores.", "gauge", "node_cpu_usage_nano_cores", []string{node}, s.Node.CPU.UsageNanoCores)
	writeMetric(w, "Node memory working set in bytes.", "gauge", "node_memory_working_set_bytes", []string{node}, s.Node.Memory.WorkingSetBytes)
	writeMetric(w, "Node network bytes received.", "counter", "node_network_receive_bytes_total", []string{node}, s.Node.Network.RxBytes)
	writeMetric(w, "Node network bytes transmitted.", "counter", "node_network_transmit_bytes_total", []string{node}, s.Node.Network.TxBytes)

	for _, p := range s.Pods {
		for _, c := range p.Containers {
			labels := []string{
				fmt.Sprintf("namespace=\"%s\"", escapeLabelValue(p.PodRef.Namespace)),
				fmt.Sprintf("pod=\"%s\"", escapeLabelValue(p.PodRef.Name)),
				fmt.Sprintf("container=\"%s\"", escapeLabelValue(c.Name)),
			}
			writeMetric(w, "CPU usage of the container in nanocores.", "gauge", "container_cpu_usage_nano_cores", labels, c.CPU.UsageNanoCores)
			writeMetric(w, "Container memory working set in bytes.", "gauge", "container_memory_working_set_bytes", labels, c.Memory.WorkingSetBytes)
		}
	}
	fmt.Fprintln(w, "up 1")
}
