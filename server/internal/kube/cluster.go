package kube

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var labelRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// IsPlatform reports whether administrators may read the logs of a namespace: neither an app's nor the cluster's own.
func IsPlatform(ns string) bool {
	return labelRE.MatchString(ns) && !isApp(ns) && !strings.HasPrefix(ns, "kube-") && ns != "default"
}

// PlatformPod is a pod of the platform itself.
type PlatformPod struct {
	Namespace, Name, Phase string
	Ready                  bool
	Restarts               int64
	Containers             []string
}

func (p *pod) allReady() bool {
	s := p.Status.ContainerStatuses
	return len(s) > 0 && !slices.ContainsFunc(s, func(c containerStatus) bool { return !c.Ready })
}

func (p *pod) restartCount() (n int64) {
	for _, s := range p.Status.ContainerStatuses {
		n += s.RestartCount
	}
	return n
}

// PlatformPods lists the pods of the platform, never an app's.
func (c *Client) PlatformPods(ctx context.Context) ([]PlatformPod, error) {
	pods, err := c.pods(ctx, "", "")
	out := []PlatformPod{}
	for i := range pods {
		p := &pods[i]
		if !IsPlatform(p.Metadata.Namespace) || p.Metadata.Name == "" {
			continue
		}
		o := PlatformPod{Namespace: p.Metadata.Namespace, Name: p.Metadata.Name, Phase: cmp.Or(p.Status.Phase, "Unknown"), Ready: p.allReady(), Restarts: p.restartCount(), Containers: []string{}}
		for _, k := range p.Spec.Containers {
			o.Containers = append(o.Containers, k.Name)
		}
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b PlatformPod) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return out, err
}

// PlatformLog reads the log of a container of the platform. One that isn't listed is ErrUnknown.
func (c *Client) PlatformLog(ctx context.Context, namespace, pod, container string, o LogOptions) ([]string, error) {
	if !IsPlatform(namespace) {
		return nil, errOutside
	}
	pods, err := c.PlatformPods(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(pods, func(p PlatformPod) bool {
		return p.Namespace == namespace && p.Name == pod && slices.Contains(p.Containers, container)
	}) {
		return nil, ErrUnknown
	}
	o.Bytes = 8 << 20
	return c.log(ctx, namespace, pod, container, o)
}

// Snapshot is how the cluster is doing.
type Snapshot struct {
	Nodes   []Node   `json:"nodes"`
	Pods    []PodUse `json:"pods"`
	Metrics bool     `json:"metrics_available"`
	Errors  []string `json:"errors"`
}

// Node is a machine of the cluster. Used values are nil without metrics.
type Node struct {
	Name           string          `json:"name"`
	Ready          bool            `json:"ready"`
	AgeS           int64           `json:"age_s"`
	CPUCapacityM   int64           `json:"cpu_capacity_m"`
	CPUAllocM      int64           `json:"cpu_allocatable_m"`
	CPURequestedM  int64           `json:"cpu_requested_m"`
	CPUUsedM       *int64          `json:"cpu_used_m"`
	MemCapacityMi  int64           `json:"mem_capacity_mi"`
	MemAllocMi     int64           `json:"mem_allocatable_mi"`
	MemRequestedMi int64           `json:"mem_requested_mi"`
	MemUsedMi      *int64          `json:"mem_used_mi"`
	Pods           int64           `json:"pods"`
	PodsCapacity   int64           `json:"pods_capacity"`
	DiskCapacityMi *int64          `json:"disk_capacity_mi"`
	DiskAllocMi    *int64          `json:"disk_allocatable_mi"`
	Conditions     map[string]bool `json:"conditions"`
}

// PodUse is a pod that hasn't finished.
type PodUse struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Node      string `json:"node"`
	Phase     string `json:"phase"`
	Ready     bool   `json:"ready"`
	Restarts  int64  `json:"restarts"`
	CPUUsedM  *int64 `json:"cpu_used_m"`
	MemUsedMi *int64 `json:"mem_used_mi"`
}

type node struct {
	Metadata meta
	Status   struct {
		Capacity, Allocatable map[string]quantity
		Conditions            []condition
		Addresses             []struct{ Type, Address string }
	}
}

func (c *Client) nodes(ctx context.Context) ([]node, error) {
	var l list[node]
	err := c.get(ctx, "/api/v1/nodes", nil, &l)
	return l.Items, err
}

// Snapshot reads the nodes, the pods and, where there are metrics, what they use.
func (c *Client) Snapshot(ctx context.Context) (*Snapshot, error) {
	nodes, err := c.nodes(ctx)
	if err != nil {
		return nil, err
	}
	pods, err := c.pods(ctx, "", "")
	if err != nil {
		return nil, err
	}
	out := &Snapshot{Nodes: []Node{}, Pods: []PodUse{}, Metrics: true, Errors: []string{}}
	var nodeUse list[struct {
		Metadata meta
		Usage    map[string]quantity
	}]
	var podUse list[struct {
		Metadata   meta
		Containers []struct{ Usage map[string]quantity }
	}]
	if err := errors.Join(c.get(ctx, "/apis/metrics.k8s.io/v1beta1/nodes", nil, &nodeUse), c.get(ctx, "/apis/metrics.k8s.io/v1beta1/pods", nil, &podUse)); err != nil {
		out.Metrics, out.Errors = false, []string{"metrics.k8s.io unavailable"}
		nodeUse.Items, podUse.Items = nil, nil
	}
	type use struct{ cpu, mem int64 }
	uses := map[[2]string]*use{}
	for _, m := range podUse.Items {
		u := &use{}
		for _, k := range m.Containers {
			u.cpu, u.mem = u.cpu+k.Usage["cpu"].milli(), u.mem+k.Usage["memory"].mi()
		}
		uses[[2]string{m.Metadata.Namespace, m.Metadata.Name}] = u
	}
	asked, count := map[string]use{}, map[string]int64{}
	for i := range pods {
		p := &pods[i]
		if p.finished() {
			continue
		}
		on := p.Spec.NodeName
		a := asked[on]
		for _, k := range p.Spec.Containers {
			want := k.Resources.Requests
			if len(want) == 0 { // Kubernetes then takes the limits
				want = k.Resources.Limits
			}
			a.cpu, a.mem = a.cpu+want["cpu"].milli(), a.mem+want["memory"].mi()
		}
		asked[on] = a
		count[on]++
		o := PodUse{Name: p.Metadata.Name, Namespace: p.Metadata.Namespace, Node: on, Phase: p.Status.Phase, Ready: p.allReady(), Restarts: p.restartCount()}
		if u := uses[[2]string{o.Namespace, o.Name}]; u != nil {
			o.CPUUsedM, o.MemUsedMi = &u.cpu, &u.mem
		}
		out.Pods = append(out.Pods, o)
	}
	amount := func(m map[string]quantity, k string, in func(quantity) int64) *int64 {
		q, ok := m[k]
		if !ok || q == "" {
			return nil
		}
		return new(in(q))
	}
	for _, n := range nodes {
		name, full, alloc := n.Metadata.Name, n.Status.Capacity, n.Status.Allocatable
		o := Node{Name: name, CPUCapacityM: full["cpu"].milli(), CPUAllocM: alloc["cpu"].milli(), CPURequestedM: asked[name].cpu, Pods: count[name],
			MemCapacityMi: full["memory"].mi(), MemAllocMi: alloc["memory"].mi(), MemRequestedMi: asked[name].mem,
			DiskCapacityMi: amount(full, "ephemeral-storage", quantity.mi), DiskAllocMi: amount(alloc, "ephemeral-storage", quantity.mi),
			Conditions: map[string]bool{"DiskPressure": false, "MemoryPressure": false, "PIDPressure": false}}
		o.PodsCapacity, _ = strconv.ParseInt(string(cmp.Or(alloc["pods"], full["pods"])), 10, 64)
		if t := n.Metadata.CreationTimestamp.time(); !t.IsZero() {
			o.AgeS = int64(time.Since(t).Seconds())
		}
		for _, k := range n.Status.Conditions {
			if _, ok := o.Conditions[k.Type]; ok && k.Status == "True" {
				o.Conditions[k.Type] = true
			}
			o.Ready = o.Ready || k.Type == "Ready" && k.Status == "True"
		}
		for _, u := range nodeUse.Items {
			if u.Metadata.Name == name {
				o.CPUUsedM, o.MemUsedMi = amount(u.Usage, "cpu", quantity.milli), amount(u.Usage, "memory", quantity.mi)
			}
		}
		out.Nodes = append(out.Nodes, o)
	}
	return out, nil
}

// Traffic is what the pods of an app received and sent since they started.
type Traffic struct{ In, Out int64 }

// Kubelets says how to ask the nodes themselves.
type Kubelets struct {
	Port int
	HTTP *http.Client
}

// Kubelets returns how to ask the nodes of this cluster. Without check, their certificates aren't verified, for clusters where
// the CA doesn't sign them.
func (c *Client) Kubelets(check bool) Kubelets {
	t := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: !check}
	if own, ok := c.http.Transport.(*http.Transport); ok {
		t.RootCAs = own.TLSClientConfig.RootCAs
	}
	return Kubelets{10250, &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{TLSClientConfig: t}}}
}

// NetworkTotals asks every node for the traffic of the apps on it, by namespace. One node that doesn't answer is an error:
// a sum without it would look like a jump the next time.
func (c *Client) NetworkTotals(ctx context.Context, k Kubelets) (map[string]Traffic, error) {
	nodes, err := c.nodes(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]Traffic{}
	for _, n := range nodes {
		at := map[string]string{}
		for _, a := range n.Status.Addresses {
			at[a.Type] = a.Address
		}
		host := cmp.Or(at["InternalIP"], at["ExternalIP"])
		if host == "" {
			return nil, fmt.Errorf("node %s has no address", n.Metadata.Name)
		}
		if err := c.traffic(ctx, k, net.JoinHostPort(host, strconv.Itoa(k.Port)), out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *Client) traffic(ctx context.Context, k Kubelets, host string, out map[string]Traffic) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/stats/summary", nil)
	if err != nil {
		return err
	}
	if c.token != nil {
		t, err := c.token()
		if err != nil {
			return err
		}
		r.Header.Set("Authorization", "Bearer "+t)
	}
	resp, err := k.HTTP.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &Error{Status: resp.StatusCode, Reason: http.StatusText(resp.StatusCode)}
	}
	type counters struct{ RxBytes, TxBytes int64 }
	var s struct {
		Pods []struct {
			PodRef  struct{ Namespace string }
			Network struct {
				counters
				Interfaces []counters
			}
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return err
	}
	for _, p := range s.Pods {
		if !isApp(p.PodRef.Namespace) {
			continue
		}
		all := p.Network.Interfaces
		if len(all) == 0 {
			all = []counters{p.Network.counters}
		}
		t := out[p.PodRef.Namespace]
		for _, i := range all {
			t.In, t.Out = t.In+i.RxBytes, t.Out+i.TxBytes
		}
		out[p.PodRef.Namespace] = t
	}
	return nil
}
