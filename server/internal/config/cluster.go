package config

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

const (
	DBCAMountDir = "/etc/picopaas"
	DBCAFileName = "db-ca.pem"
	VolumeGroup  = 10001 // the pods' fsGroup, so that any uid can write a fresh volume
)

// Egress says how apps reach a service of the platform: by address, or inside the cluster by the labels of its pods.
type Egress struct {
	InCluster bool
	CIDR      string
	Namespace string
	Labels    map[string]string
}

// Cluster is what the manifests need to know about the cluster.
type Cluster struct {
	PrivateCIDRs, ReservedCIDRs    []string // never reachable from an app
	IngressClass, IngressNamespace string
	CustomDomainIssuer             string
	VolumeStorageClass             string
	MySQL, PostgreSQL, ObjectStore Egress
	JobDeadline                    int // seconds
}

var (
	labelKeyRE   = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)
	labelValueRE = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)
	namespaceRE  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// networks returns defaults and what the variable adds. An app may reach 0.0.0.0/0 except these, and Kubernetes refuses an
// exception that isn't inside that.
func networks(name string, extra, defaults []string) ([]string, error) {
	out := slices.Clone(defaults)
	for _, n := range extra {
		p, err := netip.ParsePrefix(n)
		if err != nil || p != p.Masked() || !p.Addr().Is4() || p.Bits() == 0 {
			return nil, fmt.Errorf("%s has an invalid network %q: it must be IPv4, such as 100.0.0.0/16, and not /0", name, n)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

func podLabels(name, raw string) (map[string]string, error) {
	out := map[string]string{}
	for part := range strings.SplitSeq(raw, ",") {
		k, v, _ := strings.Cut(part, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !labelKeyRE.MatchString(k) || !labelValueRE.MatchString(v) {
			return nil, fmt.Errorf("%s must be Kubernetes labels such as app=mysql,tier=db (got %q)", name, raw)
		}
		out[k] = v
	}
	return out, nil
}

func loadCluster(str func(k, def string) string, num func(string, int) int, list func(string) []string) (c Cluster, err error) {
	keep := func(e error) {
		if err == nil {
			err = e
		}
	}
	egress := func(prefix, labels string) Egress {
		mode, ns := str(prefix+"_EGRESS_MODE", "cidr"), str(prefix+"_EGRESS_NAMESPACE", "picopaas-data")
		if mode != "cidr" && mode != "in-cluster" {
			keep(fmt.Errorf("%s_EGRESS_MODE must be cidr or in-cluster (got %q)", prefix, mode))
		}
		if !namespaceRE.MatchString(ns) {
			keep(fmt.Errorf("%s_EGRESS_NAMESPACE must be a Kubernetes namespace (got %q)", prefix, ns))
		}
		l, e := podLabels(prefix+"_EGRESS_POD_LABELS", str(prefix+"_EGRESS_POD_LABELS", labels))
		keep(e)
		return Egress{mode == "in-cluster", str(prefix+"_EGRESS_CIDR", ""), ns, l}
	}
	c = Cluster{
		IngressClass: str("INGRESS_CLASS", "traefik"), IngressNamespace: str("INGRESS_NAMESPACE", "traefik"),
		CustomDomainIssuer: str("CUSTOM_DOMAIN_ISSUER", "letsencrypt-http01-prod"),
		VolumeStorageClass: str("VOLUME_STORAGE_CLASS", "do-block-storage"), // its volumes must go away with their claim
		MySQL:              egress("MYSQL", "app=mysql"), PostgreSQL: egress("PG", "app=postgres"), ObjectStore: egress("OBJECT_STORE", "app=garage"),
		JobDeadline: num("JOB_DEADLINE_SECONDS", 600),
	}
	var e error
	c.PrivateCIDRs, e = networks("TENANT_EXTRA_PRIVATE_CIDRS", list("TENANT_EXTRA_PRIVATE_CIDRS"), []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"})
	keep(e)
	c.ReservedCIDRs, e = networks("TENANT_EXTRA_RESERVED_CIDRS", list("TENANT_EXTRA_RESERVED_CIDRS"),
		[]string{"0.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "192.0.0.0/24", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4"})
	keep(e)
	return c, err
}
