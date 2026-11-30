package main

import (
	"fmt"
	"io"
	"strconv"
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

// sample is one rendered metric line; nil 字段在收集阶段跳过（缺失 ≠ 0）
type sample struct {
	labels []string
	value  float64
}

// emit 契约: 每个 metric family 唯一 HELP/TYPE、样本连续成组；无样本时整族不输出
// （exposition 规范: 重复 HELP/TYPE 或样本不连续会被 expfmt 严格解析器拒收）
func emit(w io.Writer, help, typ, name string, samples []sample) {
	if len(samples) == 0 {
		return
	}
	fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	fmt.Fprintf(w, "# TYPE %s %s\n", name, typ)
	for _, s := range samples {
		if len(s.labels) > 0 {
			fmt.Fprintf(w, "%s{%s} %s\n", name, strings.Join(s.labels, ","), strconv.FormatFloat(s.value, 'f', -1, 64))
		} else {
			fmt.Fprintf(w, "%s %s\n", name, strconv.FormatFloat(s.value, 'f', -1, 64))
		}
	}
}

// renderMetrics 契约: 输入 Summary（字段级 *uint64，nil=缺失）+ nodeName（容器/Pod
// 指标打 node 标签）；输出节点/容器/Pod 三级指标：CPU gauge（窗口均值 nanoCores）+
// counter（累计 coreNanoSeconds→seconds，容器重启归零由 rate() 天然处理）、内存
// working_set + usage 两个 gauge、网络 RX/TX counter 仅在节点级与 Pod 级（Pod 内
// 容器共享 netns，容器级网络在原理上不存在）；缺失字段跳过样本；不自造 up
// （Prometheus 抓取循环合成）。
func renderMetrics(w io.Writer, s Summary, nodeName string) {
	nodeLabels := []string{fmt.Sprintf("node=\"%s\"", escapeLabelValue(s.Node.NodeName))}

	// 节点级
	var nCPUg, nCPUc, nMemWS, nMemUsage, nNetRx, nNetTx []sample
	if v := s.Node.CPU.UsageNanoCores; v != nil {
		nCPUg = append(nCPUg, sample{labels: nodeLabels, value: float64(*v)})
	}
	if v := s.Node.CPU.UsageCoreNanoSeconds; v != nil {
		nCPUc = append(nCPUc, sample{labels: nodeLabels, value: float64(*v) / 1e9})
	}
	if v := s.Node.Memory.WorkingSetBytes; v != nil {
		nMemWS = append(nMemWS, sample{labels: nodeLabels, value: float64(*v)})
	}
	if v := s.Node.Memory.UsageBytes; v != nil {
		nMemUsage = append(nMemUsage, sample{labels: nodeLabels, value: float64(*v)})
	}
	if v := s.Node.Network.RxBytes; v != nil {
		nNetRx = append(nNetRx, sample{labels: nodeLabels, value: float64(*v)})
	}
	if v := s.Node.Network.TxBytes; v != nil {
		nNetTx = append(nNetTx, sample{labels: nodeLabels, value: float64(*v)})
	}
	emit(w, "CPU usage of the node in nanocores, averaged over the sample window.", "gauge", "node_cpu_usage_nano_cores", nCPUg)
	emit(w, "Cumulative CPU time of the node in seconds.", "counter", "node_cpu_usage_seconds_total", nCPUc)
	emit(w, "Node memory working set in bytes.", "gauge", "node_memory_working_set_bytes", nMemWS)
	emit(w, "Node memory usage in bytes.", "gauge", "node_memory_usage_bytes", nMemUsage)
	emit(w, "Node network bytes received.", "counter", "node_network_receive_bytes_total", nNetRx)
	emit(w, "Node network bytes transmitted.", "counter", "node_network_transmit_bytes_total", nNetTx)

	// 容器级（无网络：Pod 内共享 netns；node 标签来自 env NODE_NAME，跨节点聚合必需）
	var cCPUg, cCPUc, cMemWS, cMemUsage []sample
	for _, p := range s.Pods {
		ns := escapeLabelValue(p.PodRef.Namespace)
		pod := escapeLabelValue(p.PodRef.Name)
		uid := escapeLabelValue(p.PodRef.UID)
		for _, c := range p.Containers {
			labels := []string{
				fmt.Sprintf("namespace=\"%s\"", ns),
				fmt.Sprintf("pod=\"%s\"", pod),
				fmt.Sprintf("container=\"%s\"", escapeLabelValue(c.Name)),
				fmt.Sprintf("pod_uid=\"%s\"", uid),
			}
			if nodeName != "" {
				labels = append(labels, fmt.Sprintf("node=\"%s\"", escapeLabelValue(nodeName)))
			}
			if v := c.CPU.UsageNanoCores; v != nil {
				cCPUg = append(cCPUg, sample{labels: labels, value: float64(*v)})
			}
			if v := c.CPU.UsageCoreNanoSeconds; v != nil {
				cCPUc = append(cCPUc, sample{labels: labels, value: float64(*v) / 1e9})
			}
			if v := c.Memory.WorkingSetBytes; v != nil {
				cMemWS = append(cMemWS, sample{labels: labels, value: float64(*v)})
			}
			if v := c.Memory.UsageBytes; v != nil {
				cMemUsage = append(cMemUsage, sample{labels: labels, value: float64(*v)})
			}
		}
	}
	emit(w, "CPU usage of the container in nanocores, averaged over the sample window.", "gauge", "container_cpu_usage_nano_cores", cCPUg)
	emit(w, "Cumulative CPU time of the container in seconds.", "counter", "container_cpu_usage_seconds_total", cCPUc)
	emit(w, "Container memory working set in bytes.", "gauge", "container_memory_working_set_bytes", cMemWS)
	emit(w, "Container memory usage in bytes.", "gauge", "container_memory_usage_bytes", cMemUsage)

	// Pod 级（网络只在 Pod 级出现；Pod 指标 ≠ 容器指标之和，禁止跨层相加）
	var pCPUg, pCPUc, pMemWS, pMemUsage, pNetRx, pNetTx []sample
	for _, p := range s.Pods {
		labels := []string{
			fmt.Sprintf("namespace=\"%s\"", escapeLabelValue(p.PodRef.Namespace)),
			fmt.Sprintf("pod=\"%s\"", escapeLabelValue(p.PodRef.Name)),
			fmt.Sprintf("pod_uid=\"%s\"", escapeLabelValue(p.PodRef.UID)),
		}
		if nodeName != "" {
			labels = append(labels, fmt.Sprintf("node=\"%s\"", escapeLabelValue(nodeName)))
		}
		if v := p.CPU.UsageNanoCores; v != nil {
			pCPUg = append(pCPUg, sample{labels: labels, value: float64(*v)})
		}
		if v := p.CPU.UsageCoreNanoSeconds; v != nil {
			pCPUc = append(pCPUc, sample{labels: labels, value: float64(*v) / 1e9})
		}
		if v := p.Memory.WorkingSetBytes; v != nil {
			pMemWS = append(pMemWS, sample{labels: labels, value: float64(*v)})
		}
		if v := p.Memory.UsageBytes; v != nil {
			pMemUsage = append(pMemUsage, sample{labels: labels, value: float64(*v)})
		}
		if v := p.Network.RxBytes; v != nil {
			pNetRx = append(pNetRx, sample{labels: labels, value: float64(*v)})
		}
		if v := p.Network.TxBytes; v != nil {
			pNetTx = append(pNetTx, sample{labels: labels, value: float64(*v)})
		}
	}
	emit(w, "CPU usage of the pod in nanocores, averaged over the sample window.", "gauge", "pod_cpu_usage_nano_cores", pCPUg)
	emit(w, "Cumulative CPU time of the pod in seconds.", "counter", "pod_cpu_usage_seconds_total", pCPUc)
	emit(w, "Pod memory working set in bytes.", "gauge", "pod_memory_working_set_bytes", pMemWS)
	emit(w, "Pod memory usage in bytes.", "gauge", "pod_memory_usage_bytes", pMemUsage)
	emit(w, "Pod network bytes received (shared netns, not per container).", "counter", "pod_network_receive_bytes_total", pNetRx)
	emit(w, "Pod network bytes transmitted (shared netns, not per container).", "counter", "pod_network_transmit_bytes_total", pNetTx)
}
