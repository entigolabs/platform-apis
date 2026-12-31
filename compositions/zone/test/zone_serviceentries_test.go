package test

import (
	"os/exec"
	"strings"
	"testing"
)

// helmTemplate runs helm template with exactly the given --set overrides and returns the manifest,
// istioNamespace included - so it renders nothing from zone-serviceentries.yaml unless a value
// sets one. Only the tests of that empty default below render this way; everything else goes
// through renderChart.
func helmTemplate(t *testing.T, values ...string) string {
	t.Helper()
	args := []string{"template", "test-release", chartDir}
	for _, v := range values {
		args = append(args, "--set", v)
	}
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, out)
	}
	return string(out)
}

// istioNS puts the chart on a cluster that has Istio. values.yaml leaves istioNamespace empty,
// because that is how a cluster without Istio says so and then no ServiceEntry is rendered at
// all, which would make every assertion about an entry below pass for the wrong reason.
const istioNS = "zone.istioServiceEntries.istioNamespace=istio-system"

// renderChart renders the chart on a cluster that has Istio, which is what a test of these
// entries means by "the chart". istioNS goes on first, so a test that is about istioNamespace
// itself still overrides it by passing its own - the last --set wins.
func renderChart(t *testing.T, values ...string) string {
	t.Helper()
	return helmTemplate(t, append([]string{istioNS}, values...)...)
}

// TestZoneServiceEntries covers helm/templates/zone-serviceentries.yaml, the cluster-wide
// ServiceEntries that let every Zone reach the shared infrastructure subnets while granularEgress
// is on.
func TestZoneServiceEntries(t *testing.T) {
	t.Parallel()
	const (
		granular = "zone.environmentConfig.granularEgress=true"
		dataCIDR = "zone.istioServiceEntries.data.cidrs[0]=10.0.16.0/22"
		svcCIDR  = "zone.istioServiceEntries.service.cidrs[0]=10.0.32.0/21"
	)

	t.Run("not rendered while granularEgress is off", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, dataCIDR, svcCIDR)
		if strings.Contains(out, "kind: ServiceEntry") {
			t.Fatal("a ServiceEntry was rendered with granularEgress disabled")
		}
	})

	// A ServiceEntry with spec.addresses unset matches every destination on its ports instead of
	// none, so an empty cidrs list must skip the object rather than render it without addresses.
	t.Run("a group with no cidrs is skipped", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular)
		if strings.Contains(out, "kind: ServiceEntry") {
			t.Fatal("a ServiceEntry was rendered with no cidrs, which would open every destination")
		}
	})

	t.Run("data group renders with its cidrs and ports", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, dataCIDR)
		for _, want := range []string{
			"name: platform-apis-subnet-data",
			"namespace: istio-system",
			`- "10.0.16.0/22"`,
			"resolution: NONE",
			`- "*"`,
			"number: 5432",
			"number: 6379",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered data ServiceEntry is missing %q", want)
			}
		}
		if strings.Contains(out, "platform-apis-subnet-service") {
			t.Error("the service group rendered even though it has no cidrs")
		}
	})

	t.Run("service group renders separately", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, dataCIDR, svcCIDR)
		for _, want := range []string{"platform-apis-subnet-data", "platform-apis-subnet-service", "number: 8443"} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
	})

	t.Run("istioNamespace is configurable", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, dataCIDR, "zone.istioServiceEntries.istioNamespace=mesh")
		if !strings.Contains(out, "namespace: mesh") {
			t.Error("istioNamespace override was not applied")
		}
	})

	t.Run("extraSubnets render their own entry", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			"zone.istioServiceEntries.extraSubnets[0].name=partner",
			"zone.istioServiceEntries.extraSubnets[0].cidrs[0]=10.90.0.0/24",
			"zone.istioServiceEntries.extraSubnets[0].ports[0].number=5432",
			"zone.istioServiceEntries.extraSubnets[0].ports[0].name=tcp-postgres",
			"zone.istioServiceEntries.extraSubnets[0].ports[0].protocol=TCP")
		for _, want := range []string{"platform-apis-extra-subnet-partner", `- "10.90.0.0/24"`, "number: 5432"} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered extraSubnets entry is missing %q", want)
			}
		}
	})

	// The agent renders a Terraform list with every element quoted, so a real value arrives looking
	// like '"10.0.16.0/22","10.0.20.0/22"'. Taken verbatim from a rendered biz values file.
	t.Run("quoted cidrs from the agent are unquoted", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			`zone.istioServiceEntries.data.cidrs="10.146.16.0/22"\,"10.146.20.0/22"\,"10.146.0.0/26"`,
			`zone.istioServiceEntries.podCidrs="10.146.32.0/21"\,"10.146.40.0/21"`,
			`zone.istioServiceEntries.service.cidrs="10.146.32.0/21"\,"10.146.40.0/21"`)
		for _, want := range []string{`- "10.146.16.0/22"`, `- "10.146.20.0/22"`, `- "10.146.0.0/26"`} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
		// Without unquoting, the address keeps the agent's quotes and is not a valid CIDR. Scoped
		// to our own values, since unrelated CEL elsewhere in the chart contains escaped quotes.
		if strings.Contains(out, `\"10.146.`) {
			t.Error("an address kept the quotes the agent added")
		}
		// service and podCidrs are the same value here, which is the default subnet_split_mode.
		if strings.Contains(out, "platform-apis-subnet-service") {
			t.Error("the service group rendered despite matching the quoted podCidrs")
		}
	})

	// infralib passes a subnet output through as one comma separated value, and joins two of them
	// with a comma, so the string form has to work as well as a YAML list.
	t.Run("cidrs accept a comma separated string", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			`zone.istioServiceEntries.data.cidrs=10.0.16.0/22\,10.0.20.0/22\,10.0.0.0/26`)
		for _, want := range []string{`- "10.0.16.0/22"`, `- "10.0.20.0/22"`, `- "10.0.0.0/26"`} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
	})

	// An environment with no elasticache subnets yields a trailing comma once the two outputs are
	// joined. The empty segment must be dropped, not rendered as an address.
	t.Run("empty segments in the string are dropped", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, `zone.istioServiceEntries.data.cidrs=10.0.16.0/22\,`)
		if !strings.Contains(out, `- "10.0.16.0/22"`) {
			t.Error("the populated cidr was dropped")
		}
		for _, doc := range strings.Split(out, "\n---") {
			if strings.Contains(doc, "kind: ServiceEntry") && strings.Contains(doc, `- ""`) {
				t.Error("an empty segment was rendered as an address")
			}
		}
	})

	// The data group is fed the database and the elasticache outputs joined together. An
	// environment that puts ElastiCache in the database subnets returns the same CIDRs from both,
	// so every address arrives twice.
	t.Run("repeated cidrs are listed once", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			`zone.istioServiceEntries.data.cidrs=10.160.59.0/26\,10.160.59.64/26\,10.160.59.128/26\,10.160.59.0/26\,10.160.59.64/26\,10.160.59.128/26`)
		for _, cidr := range []string{"10.160.59.0/26", "10.160.59.64/26", "10.160.59.128/26"} {
			if got := strings.Count(out, `- "`+cidr+`"`); got != 1 {
				t.Errorf("cidr %s rendered %d times, want 1", cidr, got)
			}
		}
	})

	// A repeat inside a YAML list is the same defect arriving by the other route.
	t.Run("repeated cidrs in a list are listed once", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			"zone.istioServiceEntries.data.cidrs[0]=10.0.16.0/22",
			"zone.istioServiceEntries.data.cidrs[1]=10.0.20.0/22",
			"zone.istioServiceEntries.data.cidrs[2]=10.0.16.0/22")
		if got := strings.Count(out, `- "10.0.16.0/22"`); got != 1 {
			t.Errorf("repeated cidr rendered %d times, want 1", got)
		}
		if !strings.Contains(out, `- "10.0.20.0/22"`) {
			t.Error("deduplication dropped a distinct cidr")
		}
	})

	// Both outputs empty joins to a bare ",". That must skip the group, not render an entry with
	// no addresses, which would match every destination on its ports.
	t.Run("a string of only separators is skipped", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, `zone.istioServiceEntries.data.cidrs=\,`)
		if strings.Contains(out, "kind: ServiceEntry") {
			t.Fatal("a ServiceEntry rendered from an empty cidr string, which would open every destination")
		}
	})

	// With subnet_split_mode "default" the VPC returns the same private subnet CIDRs for the
	// service and compute subnets, and Pod IPs come from the compute subnets, so the service group
	// would open its ports to every Pod. podCidrs makes that case skip itself.
	t.Run("service is skipped when its cidrs overlap podCidrs", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, dataCIDR,
			`zone.istioServiceEntries.service.cidrs=10.1.0.0/21\,10.1.8.0/21`,
			`zone.istioServiceEntries.podCidrs=10.1.0.0/21\,10.1.8.0/21`)
		if strings.Contains(out, "platform-apis-subnet-service") {
			t.Fatal("the service group rendered even though its cidrs are the Pod cidrs")
		}
		if !strings.Contains(out, "platform-apis-subnet-data") {
			t.Error("the guard wrongly dropped the data group")
		}
	})

	// With "spoke" the two are disjoint, which is when the group is worth having.
	t.Run("service renders when disjoint from podCidrs", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, dataCIDR,
			"zone.istioServiceEntries.service.cidrs=10.1.8.0/21",
			"zone.istioServiceEntries.podCidrs=10.1.16.0/21")
		if !strings.Contains(out, "platform-apis-subnet-service") {
			t.Fatal("the service group was dropped even though it does not overlap the Pod cidrs")
		}
	})

	t.Run("a partial overlap with podCidrs also skips", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, dataCIDR,
			`zone.istioServiceEntries.service.cidrs=10.1.8.0/21\,10.1.16.0/21`,
			"zone.istioServiceEntries.podCidrs=10.1.16.0/21")
		if strings.Contains(out, "platform-apis-subnet-service") {
			t.Fatal("the service group rendered despite overlapping the Pod cidrs")
		}
	})

	// The guard is deliberately not applied to the data group: silently dropping it would break
	// database access rather than over-open it.
	t.Run("the data group ignores podCidrs", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			"zone.istioServiceEntries.data.cidrs=10.1.0.0/21",
			"zone.istioServiceEntries.podCidrs=10.1.0.0/21")
		if !strings.Contains(out, "platform-apis-subnet-data") {
			t.Fatal("the data group was dropped by the podCidrs guard")
		}
	})

	// Ports have to be listed one by one: ServiceEntry has no port range syntax, and omitting
	// ports opens nothing rather than everything.
	t.Run("an extraSubnets entry without ports is skipped", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			"zone.istioServiceEntries.extraSubnets[0].name=partner",
			"zone.istioServiceEntries.extraSubnets[0].cidrs[0]=10.90.0.0/24")
		if strings.Contains(out, "platform-apis-extra-subnet-partner") {
			t.Fatal("an extraSubnets entry with no ports rendered a ServiceEntry that opens nothing")
		}
	})
}

// TestZoneServiceEntriesWithoutIstio covers the cluster that has no Istio, which an empty
// istioNamespace is how an environment says. ServiceEntry is Istio's own CRD, so there the objects
// cannot be applied at all - and one manifest ArgoCD cannot apply fails the whole platform-apis
// sync, not only the entry it came from. infralib leaves istioNamespace empty wherever the
// istio-istiod module is not installed, so this is the default rather than a corner case.
func TestZoneServiceEntriesWithoutIstio(t *testing.T) {
	t.Parallel()
	const granular = "zone.environmentConfig.granularEgress=true"

	// Everything the populated lists need, so what keeps them out of the manifest below is the
	// missing Namespace and nothing else - the same overrides through renderChart, which adds
	// istioNS, render 17 entries.
	populated := []string{
		granular,
		"zone.istioServiceEntries.region=eu-north-1",
		"zone.istioServiceEntries.data.cidrs[0]=10.0.16.0/22",
		"zone.istioServiceEntries.service.cidrs[0]=10.0.32.0/21",
		"zone.istioServiceEntries.podCidrs[0]=10.0.64.0/21",
		"zone.istioServiceEntries.extraSubnets[0].name=partner",
		"zone.istioServiceEntries.extraSubnets[0].cidrs[0]=10.90.0.0/24",
		"zone.istioServiceEntries.extraSubnets[0].ports[0].number=5432",
		"zone.istioServiceEntries.extraSubnets[0].ports[0].name=tcp-postgres",
		"zone.istioServiceEntries.extraSubnets[0].ports[0].protocol=TCP",
		"zone.istioServiceEntries.extraServices[0].name=partner",
		"zone.istioServiceEntries.extraServices[0].hosts[0]=api.partner.example.com",
	}

	// Rendered through helmTemplate, so the istioNamespace under test is the one values.yaml
	// actually ships rather than one this file chose.
	t.Run("values.yaml ships no istioNamespace", func(t *testing.T) {
		t.Parallel()
		out := helmTemplate(t, populated...)
		if strings.Contains(out, "kind: ServiceEntry") {
			t.Fatal("a ServiceEntry rendered with no istioNamespace, which no cluster without Istio can apply")
		}
	})

	// The one that has to hold in practice: an entry with the Namespace left empty would be
	// rejected for the empty metadata.namespace even where the CRD does exist. Through renderChart,
	// so it also covers a platform overriding a Namespace back to empty and not just the default.
	t.Run("an explicitly empty istioNamespace renders nothing", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, append(populated, "zone.istioServiceEntries.istioNamespace=")...)
		if strings.Contains(out, "kind: ServiceEntry") {
			t.Fatal("a ServiceEntry rendered with istioNamespace set to the empty string")
		}
		if strings.Contains(out, "platform-apis-aws-") || strings.Contains(out, "platform-apis-extra-host-") {
			t.Error("a hostname entry rendered without an istioNamespace")
		}
	})

	// Only these objects depend on Istio. A cluster without it still gets the rest of the chart,
	// Zones included, rather than losing the composition along with the entries.
	t.Run("the rest of the chart is unaffected", func(t *testing.T) {
		t.Parallel()
		out := helmTemplate(t, populated...)
		for _, want := range []string{"kind: Zone", "kind: EnvironmentConfig", "kind: Function"} {
			if !strings.Contains(out, want) {
				t.Errorf("rendering without Istio dropped %q from the chart", want)
			}
		}
	})
}

// TestZoneAWSAPIServiceEntries covers the AWS service entries in
// helm/templates/zone-serviceentries.yaml. They open the AWS APIs a tenant application calls,
// which under granularEgress are otherwise closed - including STS, without which IRSA cannot
// work at all.
func TestZoneAWSAPIServiceEntries(t *testing.T) {
	t.Parallel()
	const (
		granular = "zone.environmentConfig.granularEgress=true"
		region   = "zone.istioServiceEntries.region=eu-north-1"
	)

	t.Run("not rendered while granularEgress is off", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, region)
		if strings.Contains(out, "platform-apis-aws-") {
			t.Fatal("an AWS ServiceEntry was rendered with granularEgress disabled")
		}
	})

	// Every default host is regional, so without a region there is nothing to render. Skipping
	// beats rendering a host with the placeholder still in it, which would silently match nothing.
	t.Run("the group is skipped when no region is set", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular)
		if strings.Contains(out, "platform-apis-aws-") {
			t.Fatal("an AWS ServiceEntry was rendered without a region")
		}
	})

	t.Run("each service renders its own entry", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region)
		for _, want := range []string{
			"name: platform-apis-aws-sts",
			"name: platform-apis-aws-s3",
			"name: platform-apis-aws-ecr",
			"name: platform-apis-aws-rds",
			"name: platform-apis-aws-elasticache",
			"name: platform-apis-aws-kms",
			"name: platform-apis-aws-secretsmanager",
			"name: platform-apis-aws-ec2",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
	})

	t.Run("hosts carry the region, the protocol and the resolution Envoy needs", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region)
		for _, want := range []string{
			`- "sts.eu-north-1.amazonaws.com"`,
			`- "kms.eu-north-1.amazonaws.com"`,
			"resolution: DNS",
			"number: 443",
			"protocol: TLS",
			`- "*"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
	})

	// A host that AWS does not regionalise is used as written. Older SDKs still call global STS,
	// and losing it would break them while the regional host kept working.
	t.Run("a host without the placeholder is kept as written", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region)
		if !strings.Contains(out, `- "sts.amazonaws.com"`) {
			t.Error("the global STS host was dropped")
		}
	})

	// Under resolution DNS with no endpoints Istio requires a host it can resolve, and its
	// validating webhook rejects a wildcard against the whole chart at apply time rather than
	// against the one entry - so the chart refuses one at render, wherever it sits in the name.
	// Failing the render names the host and says why, instead of leaving it to the webhook to
	// reject the entire platform-apis sync minutes later.
	t.Run("a wildcard host fails the render", func(t *testing.T) {
		t.Parallel()
		for _, host := range []string{
			`*.s3.{region}.amazonaws.com`, // leading label, the virtual-hosted bucket form
			`s3.*.amazonaws.com`,          // and anywhere else, which Istio rejects just the same
		} {
			out, err := exec.Command("helm", "template", "test-release", chartDir,
				"--set", istioNS, "--set", granular, "--set", region,
				"--set", "zone.istioServiceEntries.awsApis.services[0].name=s3",
				"--set", "zone.istioServiceEntries.awsApis.services[0].hosts[0]="+host).CombinedOutput()
			if err == nil {
				t.Errorf("wildcard host %q rendered instead of failing", host)
				continue
			}
			if !strings.Contains(string(out), "is a wildcard") {
				t.Errorf("the failure for %q does not explain the wildcard: %s", host, out)
			}
		}
	})

	// A leftover placeholder is not a rendering error, it is a host that matches nothing, so the
	// Pod gets a blackhole instead of the API. Scoped to our own hosts.
	t.Run("no host keeps an unsubstituted placeholder", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region)
		if strings.Contains(out, "{region}") {
			t.Error("a host kept the {region} placeholder")
		}
	})

	// Overriding services replaces the default list rather than merging into it, which is how Helm
	// treats every list, so each of these passes a complete list.
	t.Run("a service with no hosts is skipped", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region,
			"zone.istioServiceEntries.awsApis.services[0].name=empty",
			"zone.istioServiceEntries.awsApis.services[1].name=present",
			"zone.istioServiceEntries.awsApis.services[1].hosts[0]=present.{region}.amazonaws.com")
		if strings.Contains(out, "platform-apis-aws-empty") {
			t.Fatal("a service with no hosts rendered a ServiceEntry, which opens nothing")
		}
		if !strings.Contains(out, "platform-apis-aws-present") {
			t.Error("skipping the empty service dropped the one next to it")
		}
	})

	t.Run("a custom service brings its own name, hosts and ports", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region,
			"zone.istioServiceEntries.awsApis.services[0].name=renamed",
			"zone.istioServiceEntries.awsApis.services[0].hosts[0]=example.{region}.amazonaws.com",
			"zone.istioServiceEntries.awsApis.services[0].ports[0].number=8443",
			"zone.istioServiceEntries.awsApis.services[0].ports[0].name=tls-alt",
			"zone.istioServiceEntries.awsApis.services[0].ports[0].protocol=TLS")
		for _, want := range []string{
			"name: platform-apis-aws-renamed",
			`- "example.eu-north-1.amazonaws.com"`,
			"number: 8443",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered custom service is missing %q", want)
			}
		}
		if strings.Contains(out, "number: 443") {
			t.Error("the per-service ports were ignored in favour of the group default")
		}
	})

	t.Run("istioNamespace applies to the AWS entries too", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region, "zone.istioServiceEntries.istioNamespace=mesh")
		if strings.Contains(out, "namespace: istio-system") {
			t.Error("an AWS entry stayed in istio-system after the override")
		}
	})
}

func TestZoneGoogleAPIServiceEntries(t *testing.T) {
	t.Parallel()
	const (
		granular = "zone.environmentConfig.granularEgress=true"
		google   = "global.cloudProvider=google"
	)

	t.Run("not rendered on another cloud", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, "zone.istioServiceEntries.region=eu-north-1")
		if strings.Contains(out, "platform-apis-google-") {
			t.Fatal("a Google ServiceEntry was rendered on AWS")
		}
	})

	t.Run("each service renders its own entry without a region", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, google)
		for _, want := range []string{
			"name: platform-apis-google-iamcredentials",
			"name: platform-apis-google-storage",
			"name: platform-apis-google-secretmanager",
			"name: platform-apis-google-kms",
			`- "storage.googleapis.com"`,
			`- "cloudkms.googleapis.com"`,
			"resolution: DNS",
			"protocol: TLS",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
		if strings.Contains(out, "platform-apis-aws-") || strings.Contains(out, "platform-apis-oci-") {
			t.Error("an AWS or OCI ServiceEntry was rendered on Google")
		}
	})

	t.Run("the metadata server is opened by address", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, google)
		entry := out[strings.Index(out, "name: platform-apis-google-metadata-server"):]
		entry = entry[:strings.Index(entry, "\n---")]
		for _, want := range []string{`- "169.254.169.254"`, "resolution: NONE", "number: 80", "protocol: TCP"} {
			if !strings.Contains(entry, want) {
				t.Errorf("the metadata server entry is missing %q:\n%s", want, entry)
			}
		}
	})
}

// TestZoneExtraServices covers istioServiceEntries.extraServices, the hostname entries an
// environment adds. Helm replaces a list rather than merging into it, so opening one more endpoint
// through the AWS defaults would mean restating every host to keep them; these are added on top.
// It also covers the naming that keeps the lists apart: each renders under a prefix no other list
// can produce, so no name chosen in one can collide with a name from another.
func TestZoneExtraServices(t *testing.T) {
	t.Parallel()
	const (
		granular  = "zone.environmentConfig.granularEgress=true"
		region    = "zone.istioServiceEntries.region=eu-north-1"
		extraName = "zone.istioServiceEntries.extraServices[0].name=bedrock"
		extraHost = "zone.istioServiceEntries.extraServices[0].hosts[0]=bedrock-runtime.{region}.amazonaws.com"
	)

	t.Run("an extra service renders next to the defaults", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region, extraName, extraHost)
		for _, want := range []string{
			"name: platform-apis-extra-host-bedrock",
			`- "bedrock-runtime.eu-north-1.amazonaws.com"`,
			"name: platform-apis-aws-sts",
			"name: platform-apis-aws-s3",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
	})

	t.Run("an extra service can set its own ports", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region,
			"zone.istioServiceEntries.extraServices[0].name=partner",
			"zone.istioServiceEntries.extraServices[0].hosts[0]=api.partner.example.com",
			"zone.istioServiceEntries.extraServices[0].ports[0].number=8443",
			"zone.istioServiceEntries.extraServices[0].ports[0].name=tls-https-alt",
			"zone.istioServiceEntries.extraServices[0].ports[0].protocol=TLS")
		for _, want := range []string{"name: platform-apis-extra-host-partner", "number: 8443"} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
	})

	// An endpoint listed here may not be an AWS one, so it must not be held back by the region the
	// default set needs.
	t.Run("an extra service without a region still renders", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			"zone.istioServiceEntries.extraServices[0].name=partner",
			"zone.istioServiceEntries.extraServices[0].hosts[0]=api.partner.example.com")
		if !strings.Contains(out, "name: platform-apis-extra-host-partner") {
			t.Error("an extra service with no regional host was dropped with the defaults")
		}
		if strings.Contains(out, "platform-apis-aws-sts") {
			t.Error("the default services rendered without a region")
		}
	})

	// Rendering sts..amazonaws.com, or the placeholder verbatim, would be a host that quietly
	// matches nothing. Dropping it leaves the entry with only hosts that can work.
	t.Run("a host needing a region is dropped while none is set", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, extraName, extraHost,
			"zone.istioServiceEntries.extraServices[0].hosts[1]=bedrock.example.com")
		if strings.Contains(out, "{region}") || strings.Contains(out, "bedrock-runtime..amazonaws.com") {
			t.Error("a host that needs a region was rendered without one")
		}
		if !strings.Contains(out, `- "bedrock.example.com"`) {
			t.Error("the host that does not need a region was dropped too")
		}
	})

	t.Run("an extra service left with no hosts is skipped", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, extraName, extraHost)
		if strings.Contains(out, "platform-apis-extra-host-bedrock") {
			t.Fatal("an extra service whose only host needs a region rendered anyway")
		}
	})

	// Each list renders under a prefix of its own, so a name reused across lists adds an entry
	// rather than replacing one. An extraSubnets entry named after a built-in group is the case
	// that would otherwise silently take the built-in's place.
	t.Run("an extra subnet named after a built-in group sits next to it", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular,
			"zone.istioServiceEntries.data.cidrs=10.0.16.0/22",
			"zone.istioServiceEntries.extraSubnets[0].name=data",
			"zone.istioServiceEntries.extraSubnets[0].cidrs=10.9.0.0/16",
			"zone.istioServiceEntries.extraSubnets[0].ports[0].number=9092",
			"zone.istioServiceEntries.extraSubnets[0].ports[0].name=tcp-kafka",
			"zone.istioServiceEntries.extraSubnets[0].ports[0].protocol=TCP")
		for _, want := range []string{
			"name: platform-apis-subnet-data",
			"name: platform-apis-extra-subnet-data",
			`- "10.0.16.0/22"`,
			`- "10.9.0.0/16"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
		if strings.Count(out, "name: platform-apis-subnet-data\n") != 1 {
			t.Error("the built-in data group was rendered more than once")
		}
	})

	// An extra named after an AWS service is not a collision: the two render under different
	// names, so both survive.
	t.Run("an extra may reuse an AWS service name", func(t *testing.T) {
		t.Parallel()
		out := renderChart(t, granular, region,
			"zone.istioServiceEntries.extraServices[0].name=s3",
			"zone.istioServiceEntries.extraServices[0].hosts[0]=s3.example.com")
		for _, want := range []string{"name: platform-apis-extra-host-s3", "name: platform-apis-aws-s3"} {
			if !strings.Contains(out, want) {
				t.Errorf("rendered output is missing %q", want)
			}
		}
	})
}
