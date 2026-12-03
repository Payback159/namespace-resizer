// Package sizing computes quota resize decisions. It has no Kubernetes client
// dependency: every function takes plain values and an explicit clock, so the
// time-dependent shrink gates can be tested exhaustively.
package sizing

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// ParseEventMessage extracts every requested resource and quantity from a
// ResourceQuota "exceeded quota" event message, e.g.
// "exceeded quota: my-quota, requested: limits.cpu=1,requests.cpu=500m, used: ..., limited: ...".
// Kubernetes joins several resources with "," and no space, the same
// separator the message uses between its sections, so the requested section
// is cut out first.
func ParseEventMessage(message string) (map[corev1.ResourceName]resource.Quantity, error) {
	_, rest, ok := strings.Cut(message, "requested: ")
	if !ok {
		return nil, fmt.Errorf("failed to parse message: no requested section")
	}
	section, _, _ := strings.Cut(rest, ", used: ")
	requested := map[corev1.ResourceName]resource.Quantity{}
	for _, pair := range strings.Split(section, ",") {
		name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok {
			continue
		}
		qty, err := resource.ParseQuantity(value)
		if err != nil {
			continue
		}
		requested[corev1.ResourceName(name)] = qty
	}
	if len(requested) == 0 {
		return nil, fmt.Errorf("failed to parse message: no requested resources")
	}
	return requested, nil
}

// WorkloadKey strips the last segment (after the last hyphen) of a Pod or
// object name to identify the owning workload.
// e.g. "app-a-6b474476c4-xfg2z" -> "app-a-6b474476c4" (ReplicaSet name)
// e.g. "app-b-deployment-12345" -> "app-b-deployment"
// e.g. "web-0" -> "web" (StatefulSet)
func WorkloadKey(name string) string {
	// Heuristic: Strip the last segment (after the last hyphen) to identify the workload.
	// e.g. "app-a-6b474476c4-xfg2z" -> "app-a-6b474476c4" (ReplicaSet name)
	// e.g. "app-b-deployment-12345" -> "app-b-deployment"
	// e.g. "web-0" -> "web" (StatefulSet)
	lastHyphen := strings.LastIndex(name, "-")
	if lastHyphen == -1 {
		return name
	}
	return name[:lastHyphen]
}

// podQuotaKey maps a container resource name onto the quota key it is
// charged to: "cpu" -> "requests.cpu"/"limits.cpu", and the same for memory,
// ephemeral-storage, hugepages and extended resources such as
// "nvidia.com/gpu" -> "requests.nvidia.com/gpu". Requests and limits must
// never share a key: summing them double-counted every resource not
// spelled out in an explicit list.
func podQuotaKey(name corev1.ResourceName, isLimit bool) corev1.ResourceName {
	if isLimit {
		return corev1.ResourceName("limits." + string(name))
	}
	return corev1.ResourceName("requests." + string(name))
}

// PodRequests computes the effective resource requests/limits for a PodSpec,
// keyed by quota key (see podQuotaKey). The effective value is
// max(sum(app containers), max(init containers)) per key.
func PodRequests(spec corev1.PodSpec) map[corev1.ResourceName]int64 {
	reqs := make(map[corev1.ResourceName]int64)
	for _, c := range spec.Containers {
		for name, qty := range c.Resources.Requests {
			reqs[podQuotaKey(name, false)] += qty.MilliValue()
		}
		for name, qty := range c.Resources.Limits {
			reqs[podQuotaKey(name, true)] += qty.MilliValue()
		}
	}
	for _, c := range spec.InitContainers {
		for name, qty := range c.Resources.Requests {
			key := podQuotaKey(name, false)
			reqs[key] = max(reqs[key], qty.MilliValue())
		}
		for name, qty := range c.Resources.Limits {
			key := podQuotaKey(name, true)
			reqs[key] = max(reqs[key], qty.MilliValue())
		}
	}
	return reqs
}

// PVCRequests sums the storage requests across a set of PVC templates,
// mapping the short "storage" key onto the quota-scoped "requests.storage" key.
func PVCRequests(templates []corev1.PersistentVolumeClaim) map[corev1.ResourceName]int64 {
	reqs := make(map[corev1.ResourceName]int64)
	for _, pvc := range templates {
		// Requests
		for name, qty := range pvc.Spec.Resources.Requests {
			key := name
			if name == corev1.ResourceStorage {
				key = corev1.ResourceRequestsStorage
			}
			reqs[key] += qty.MilliValue()
		}
	}
	return reqs
}
