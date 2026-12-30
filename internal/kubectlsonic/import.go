// SPDX-License-Identifier: Apache-2.0

package kubectlsonic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// importKind is how an imported object of one kind becomes a manifest.
type importKind struct {
	// word is the kind's part of the object name.
	word string
	// identity are the spec fields that say what on the switch the object is
	// about. Two objects of a switch with the same identity contradict each
	// other. Empty for a kind of which a switch has one.
	identity []string
}

// importKinds are the kinds by the switchlet's name; the API kind is Switch
// and that name, except for Port. A test checks that none is missing.
var importKinds = map[string]importKind{
	"System":        {word: "system"},
	"Management":    {word: "management"},
	importPort:      {word: "", identity: []string{"nativeName"}},
	"PortChannel":   {word: "lag", identity: []string{"name"}},
	"VLAN":          {word: "vlan", identity: []string{"vlanID"}},
	"VRF":           {word: "vrf", identity: []string{"name"}},
	"L3Interface":   {word: "l3", identity: []string{"name"}},
	"StaticRoute":   {word: "route", identity: []string{"vrf", "prefix"}},
	"BGP":           {word: "bgp", identity: []string{"vrf"}},
	"BGPPeer":       {word: "bgp-peer", identity: []string{"vrf", "address"}},
	"VXLANTunnel":   {word: "vxlan"},
	"VLANVNI":       {word: "vni", identity: []string{"vlanID"}},
	"EVPN":          {word: "evpn"},
	"EVPNPeer":      {word: "evpn-peer", identity: []string{"address"}},
	"DHCPRelay":     {word: "dhcp-relay", identity: []string{"vlanID"}},
	"MLAG":          {word: "mlag"},
	"ACLPolicy":     {word: "acl", identity: []string{"name"}},
	"ACLBinding":    {word: "acl-binding", identity: []string{"policy"}},
	"QoSMap":        {word: "qos-map", identity: []string{"name"}},
	"Scheduler":     {word: "scheduler", identity: []string{"name"}},
	"QoSBinding":    {word: "qos", identity: []string{"interfaceName"}},
	"BufferPool":    {word: "buffer-pool", identity: []string{"name"}},
	"BufferProfile": {word: "buffer-profile", identity: []string{"name"}},
	"BufferPG":      {word: "buffer-pg", identity: []string{"interfaceName", "range"}},
	"BufferQueue":   {word: "buffer-queue", identity: []string{"interfaceName", "range"}},
}

// importPort is the only kind with another name in the API.
const importPort = "Port"

// importPolicy is the policy of every printed object, and the default.
const importPolicy = string(api.NetworkManagementPolicyObserve)

func importAPIKind(kind string) string {
	if kind == importPort {
		return "SwitchInterface"
	}
	return "Switch" + kind
}

// of returns the identity of a spec. Addresses are compared in their
// canonical form, and an absent VRF is the default one.
func (k importKind) of(spec map[string]any) string {
	parts := make([]string, 0, len(k.identity))
	for _, field := range k.identity {
		v := ""
		if spec[field] != nil {
			v = fmt.Sprint(spec[field])
		}
		if field == "vrf" && v == "" {
			v = "default"
		}
		if a, err := netip.ParseAddr(v); err == nil {
			v = a.String()
		} else if p, err := netip.ParsePrefix(v); err == nil {
			v = p.Masked().String()
		}
		parts = append(parts, v)
	}
	return strings.Join(parts, "|")
}

// ImportOptions are what a report does not say.
type ImportOptions struct {
	// Switch is the Switch the objects refer to, SwitchUID its UID.
	Switch    string
	SwitchUID types.UID
	// MLAGPeer is the Switch of the other MLAG node.
	MLAGPeer string
	// SecretNamespace is where the Secret of the SNMP community will be.
	SecretNamespace string
	// Existing returns every object of an API kind in the cluster.
	Existing func(apiKind string) ([]unstructured.Unstructured, error)
	// Check returns why the cluster would not accept obj: a refusal of its
	// content is an importRefusal, any other error ends the import. created
	// is false for a SwitchInterface, which exists.
	Check func(obj *unstructured.Unstructured, created bool) error
}

// ImportResult is what an import prints.
type ImportResult struct {
	// Objects are the manifests, all with managementPolicy Observe.
	Objects []*unstructured.Unstructured
	// Existing are the objects in the cluster that are about configuration
	// the switch reports. That configuration is in no manifest, and is not
	// among the gaps: how the two differ is in here.
	Existing []ImportExisting
	// Gaps is configuration that is in no manifest and that no such object
	// is about.
	Gaps []switchcommand.ImportGap
	// CommunitySecret is the Secret, NAMESPACE/NAME, that the user has to
	// create with the SNMP community; empty without one.
	CommunitySecret string
}

// importRefusal says that the cluster refuses an object for its content.
type importRefusal struct{ error }

// importManifests is the state of ImportManifests.
type importManifests struct {
	ImportOptions
	res *ImportResult
	// existing are the objects in the cluster by the switchlet's kind, taken
	// their names and uses how many objects of the report would have a name,
	// both as KIND/NAME.
	existing map[string][]unstructured.Unstructured
	taken    map[string]bool
	uses     map[string]int
	// mappings are the names of the SwitchVLANVNIs by the report's names.
	mappings map[string]string
}

// ImportManifests turns a report into manifests. It never returns a
// manifest whose application would change an object that declares anything:
// an object about the same configuration is compared in Existing instead. The
// SwitchInterfaces are the exception, because the manager creates them; one
// is completed while it only observes and declares no speed, MTU or FEC.
func ImportManifests(report *switchcommand.ImportReport, o ImportOptions) (*ImportResult, error) {
	m := &importManifests{ImportOptions: o, res: &ImportResult{Gaps: slices.Clone(report.Gaps)},
		existing: map[string][]unstructured.Unstructured{}, taken: map[string]bool{}, uses: map[string]int{}, mappings: map[string]string{}}
	specs := make([]map[string]any, len(report.Objects))
	for n, obj := range report.Objects {
		if _, ok := importKinds[obj.Kind]; !ok {
			return nil, fmt.Errorf("the switch reports the kind %q, which this kubectl sonic does not know; use the kubectl sonic of the switchlet's release", obj.Kind)
		}
		if err := m.read(obj.Kind); err != nil {
			return nil, err
		}
		if err := utiljson.Unmarshal(obj.Spec, &specs[n]); err != nil {
			return nil, fmt.Errorf("the spec of a %s in the report is not valid: %w", obj.Kind, err)
		}
		m.uses[obj.Kind+"/"+importName(o.Switch, obj.Kind, specs[n], false)]++
	}
	for n, obj := range report.Objects {
		refusal, err := m.add(obj, specs[n])
		if err != nil {
			return nil, err
		}
		if refusal != "" {
			m.res.Gaps = append(m.res.Gaps, importObjectGaps(obj, refusal)...)
		}
	}
	return m.res, nil
}

// read reads the existing objects of a kind once.
func (m *importManifests) read(kind string) error {
	if _, ok := m.existing[kind]; ok {
		return nil
	}
	list, err := m.Existing(importAPIKind(kind))
	if err != nil {
		return err
	}
	m.existing[kind] = list
	for _, e := range list {
		m.taken[kind+"/"+e.GetName()] = true
	}
	return nil
}

// add adds the manifest of an object, or names the objects that describe
// it already. It returns why the object is in neither.
func (m *importManifests) add(obj switchcommand.ImportObject, spec map[string]any) (refusal string, err error) {
	apiKind := importAPIKind(obj.Kind)
	found := importMatches(m.existing[obj.Kind], m.Switch, importKinds[obj.Kind], spec)
	created, name := true, importName(m.Switch, obj.Kind, spec, false)
	switch {
	case obj.Kind == importPort && len(found) == 0:
		return "there is no SwitchInterface for the port yet; the manager creates one per port the switch reports. Run the import again when it exists", nil
	case obj.Kind == importPort && len(found) == 1 && importCompletes(&found[0], m.ImportOptions):
		created, name = false, found[0].GetName()
		spec["handle"], _, _ = unstructured.NestedString(found[0].Object, "spec", "handle")
	case len(found) > 0:
		m.exists(obj, spec, found)
		return "", nil
	case m.uses[obj.Kind+"/"+name] > 1 || m.taken[obj.Kind+"/"+name]:
		name = importName(m.Switch, obj.Kind, spec, true)
		if m.taken[obj.Kind+"/"+name] {
			return fmt.Sprintf("a %s for another configuration has the name %s", apiKind, name), nil
		}
	}
	secret, refusal, err := m.complete(obj, spec)
	if err != nil || refusal != "" {
		return refusal, err
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.GroupVersion.String(), "kind": apiKind, "metadata": map[string]any{"name": name}, "spec": spec,
	}}
	raw, err := yaml.Marshal(u.Object)
	if err != nil {
		return "", err
	}
	if EscapeControl(string(raw)) != string(raw) {
		return "a value has characters that control a terminal or cannot be seen", nil
	}
	if err := m.Check(u, created); err != nil {
		if refused := (importRefusal{}); errors.As(err, &refused) {
			return fmt.Sprintf("the cluster does not accept the %s: %v", apiKind, err), nil
		}
		return "", err
	}
	if obj.Kind == "VLANVNI" {
		m.mappings[importVNIName(spec)] = name
	}
	if secret != "" {
		m.res.CommunitySecret = secret
	}
	m.res.Objects = append(m.res.Objects, u)
	return "", nil
}

// exists compares the objects that are about the same as spec with it.
func (m *importManifests) exists(obj switchcommand.ImportObject, spec map[string]any, found []unstructured.Unstructured) {
	// A reference without an object stays as it is, and differs.
	_ = importRenameMappings(spec, m.mappings)
	for _, e := range found {
		have, _, _ := unstructured.NestedMap(e.Object, "spec")
		policy, _ := have["managementPolicy"].(string)
		if policy == "" {
			policy = importPolicy
		}
		out := ImportExisting{Kind: importAPIKind(obj.Kind), Name: e.GetName(), Policy: policy}
		importCompare(obj, spec, have, &out)
		m.res.Existing = append(m.res.Existing, out)
	}
	if obj.Kind == "VLANVNI" && len(found) == 1 {
		m.mappings[importVNIName(spec)] = found[0].GetName()
	}
}

// complete adds what the switch cannot know. secret is the Secret,
// NAMESPACE/NAME, that the spec refers to.
func (m *importManifests) complete(obj switchcommand.ImportObject, spec map[string]any) (secret, refusal string, err error) {
	spec["switchRef"] = map[string]any{"name": m.Switch}
	spec["managementPolicy"] = importPolicy
	if obj.SNMPCommunity {
		snmp, ok := spec["snmp"].(map[string]any)
		if !ok {
			return "", "", errors.New("the report has an SNMP community without SNMP settings")
		}
		name := importFit(m.Switch, "-snmp")
		snmp["communitySecretRef"] = map[string]any{"namespace": m.SecretNamespace, "name": name, "key": "community"}
		secret = m.SecretNamespace + "/" + name
	}
	if obj.Kind == "MLAG" {
		if m.MLAGPeer == "" {
			return "", "a SwitchMLAG names the Switch of the other node; run the import again with --mlag-peer SWITCH", nil
		}
		spec["peerSwitchRef"] = map[string]any{"name": m.MLAGPeer}
	}
	if missing := importRenameMappings(spec, m.mappings); missing != "" {
		return "", fmt.Sprintf("the object refers to the SwitchVLANVNI of %s, which is not printed", missing), nil
	}
	return secret, "", nil
}

func importVNIName(spec map[string]any) string {
	id, _ := spec["vlanID"].(int64)
	return switchcommand.ImportMappingRef(uint32(id))
}

// importRenameMappings gives the mapping references the names the objects
// have, and returns the first that has none.
func importRenameMappings(spec map[string]any, names map[string]string) string {
	refs, _ := spec["mappingRefs"].([]any)
	for _, r := range refs {
		ref, _ := r.(map[string]any)
		name, _ := ref["name"].(string)
		if names[name] == "" {
			return name
		}
		ref["name"] = names[name]
	}
	return ""
}

// importMatches returns the objects of the switch that are about the same
// configuration as spec.
func importMatches(list []unstructured.Unstructured, switchName string, k importKind, spec map[string]any) []unstructured.Unstructured {
	want := k.of(spec)
	var out []unstructured.Unstructured
	for _, e := range list {
		ref, _, _ := unstructured.NestedString(e.Object, "spec", "switchRef", "name")
		have, _, _ := unstructured.NestedMap(e.Object, "spec")
		if ref == switchName && k.of(have) == want {
			out = append(out, e)
		}
	}
	return out
}

// importCompletes reports whether e is a SwitchInterface as the manager
// creates it: it observes, and declares nothing an import would replace.
func importCompletes(e *unstructured.Unstructured, o ImportOptions) bool {
	spec, _, _ := unstructured.NestedMap(e.Object, "spec")
	for _, f := range []string{"speed", "mtu", "fec"} {
		if spec[f] != nil {
			return false
		}
	}
	owner := metav1.GetControllerOf(e)
	_, admin := e.GetAnnotations()["sonic.k8c.io/manage-admin-state"]
	return (spec["managementPolicy"] == nil || spec["managementPolicy"] == importPolicy) && !admin && e.GetDeletionTimestamp().IsZero() &&
		owner != nil && owner.Kind == "Switch" && owner.UID == o.SwitchUID
}

// importObjectGaps returns the configuration of an object that is not
// printed.
func importObjectGaps(obj switchcommand.ImportObject, reason string) []switchcommand.ImportGap {
	out := make([]switchcommand.ImportGap, 0, len(obj.Rows))
	for _, r := range obj.Rows {
		table, key, _ := strings.Cut(r.Key, "|")
		fields := slices.DeleteFunc(slices.Clone(r.Fields), func(f string) bool { return f == "NULL" })
		for n := range fields {
			fields[n] = strings.TrimSuffix(fields[n], "@")
		}
		out = append(out, switchcommand.ImportGap{Table: table, Keys: []string{key}, Fields: fields, Reason: reason})
	}
	return out
}

// importName returns the object's name: the switch, the kind and what the
// object is about. With unique, a hash keeps it apart from another object
// whose name would be the same.
func importName(switchName, kind string, spec map[string]any, unique bool) string {
	k := importKinds[kind]
	identity := k.of(spec)
	slug := strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '-'
	}, identity), "-")
	suffix := ""
	for _, part := range []string{k.word, slug} {
		if part != "" {
			suffix += "-" + part
		}
	}
	if unique {
		suffix += "-" + importHash(identity)
	}
	return importFit(switchName, suffix)
}

// importFit joins a name and a suffix; what is too long for an object name
// is cut and gets a hash.
func importFit(name, suffix string) string {
	if full := name + suffix; len(full) <= validation.DNS1123SubdomainMaxLength {
		return full
	}
	hash := "-" + importHash(name+suffix)
	return strings.TrimRight((name + suffix)[:validation.DNS1123SubdomainMaxLength-len(hash)], "-.") + hash
}

func importHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func importCommand(o *Options) *cobra.Command {
	f := &runFlags{}
	var peer, secretNamespace string
	cmd := &cobra.Command{
		Use:   "import SWITCH",
		Short: "Print manifests for the running configuration of a switch",
		Long: `Print manifests that describe the running configuration of a switch, to bring
a switch that is configured already under the operator.

The switch reads its configuration and changes nothing; the plugin changes no
object of the cluster except the SwitchCommand that carries the request. The
manifests go to standard output, everything else to standard error, so the
output can go to a file:

  kubectl sonic import leaf-01 > leaf-01-config.yaml

Every object has managementPolicy: Observe. The switch has checked that each
one, set to Manage, changes nothing. Read the list on standard error: it names
the configuration that is in no manifest, by table, key and field. The operator
leaves that configuration as it is. Applying the output changes no setting, but
the switchlet then saves the whole running configuration, with whatever somebody
changed on the switch and did not save. Secrets are never shown: the output refers to
the Secrets that you have to create.

Import again directly before you set a SwitchSystem or a SwitchManagement to
Manage, and compare. These two hold whole sets: all NTP servers, the SNMP community
and users, and the addresses of eth0. If the switch has one that the object does not
have, for example because somebody added it after the import or because of a typo in
the Secret with the community, the switch refuses the object with ForeignConflict
and rolls the whole generation back. Once it has applied the object, the object
replaces the set instead, until a generation without these settings is applied:
the object is deleted, set to Observe, or left out, for example because its Secret
is missing. The next object is then checked like the first one.

What an object in the cluster is about already is not printed. Standard error
names that object and the fields in which the switch differs from it. Only a SwitchInterface that the manager created, and that
declares no speed, MTU or FEC, is printed under its existing name.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return o.runImport(cmd.Context(), args[0], peer, secretNamespace, f, &escapingWriter{w: cmd.ErrOrStderr()})
		},
	}
	f.addWaiting(cmd)
	cmd.Flags().StringVar(&peer, "mlag-peer", "", "Name of the Switch that is the other MLAG node; without it a SwitchMLAG is not printed")
	cmd.Flags().StringVar(&secretNamespace, "secret-namespace", "sonic-operator-system", "Namespace of the Secret that the output refers to for the SNMP community")
	return cmd
}

func (o *Options) runImport(ctx context.Context, switchName, peer, secretNamespace string, f *runFlags, stderr io.Writer) error {
	c, err := o.client()
	if err != nil {
		return err
	}
	sw := &api.Switch{}
	if err := c.Get(ctx, client.ObjectKey{Name: switchName}, sw); err != nil {
		return err
	}
	if peer == switchName {
		return errors.New("--mlag-peer is the switch itself; name the other node")
	}
	if peer != "" {
		if err := c.Get(ctx, client.ObjectKey{Name: peer}, &api.Switch{}); err != nil {
			return fmt.Errorf("--mlag-peer: %w", err)
		}
	}
	if err := importSupported(ctx, c, o.Namespace, switchName); err != nil {
		return err
	}
	// Before the switch is asked: without the right to list, an existing
	// object would go unnoticed.
	existing := map[string][]unstructured.Unstructured{}
	for kind := range importKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(api.GroupVersion.WithKind(importAPIKind(kind) + "List"))
		if err := c.List(ctx, list); err != nil {
			return fmt.Errorf("the import has to know which objects exist already, but cannot list the %s objects: %w", importAPIKind(kind), err)
		}
		existing[importAPIKind(kind)] = list.Items
	}
	req, err := f.request(o, api.SwitchCommandImport)
	if err != nil {
		return err
	}
	st, err := o.execute(ctx, switchName, req, f)
	if err != nil {
		return err
	}
	if st.Phase != api.SwitchCommandSucceeded {
		return fmt.Errorf("%s on %s: %s %s: %s", st.Command, switchName, st.Phase, st.Reason, st.Message)
	}
	if st.OutputTruncated {
		return errors.New("the switch cut its report at the output limit; raise --switchlet-command-output-bytes on the switch and run the import again")
	}
	report, err := switchcommand.DecodeImport(st.Output)
	if err != nil {
		return err
	}
	check := &importCheck{ctx: ctx, c: c}
	res, err := ImportManifests(report, ImportOptions{Switch: switchName, SwitchUID: sw.UID, MLAGPeer: peer, SecretNamespace: secretNamespace,
		Existing: func(kind string) ([]unstructured.Unstructured, error) { return existing[kind], nil }, Check: check.run})
	if err != nil {
		return err
	}
	return printImport(o.out(), stderr, res, check.forbidden)
}

// importSupported returns an error when the switchlet cannot run an import.
func importSupported(ctx context.Context, c client.Reader, namespace, switchName string) error {
	key, err := objectKey(ctx, c, namespace, switchName)
	if err != nil {
		return err
	}
	sc := &api.SwitchConfig{}
	if err := c.Get(ctx, key, sc); client.IgnoreNotFound(err) != nil {
		return err
	}
	if sc.Status.Driver == nil {
		return fmt.Errorf("the switchlet of %s has not reported yet; see kubectl sonic status %s", switchName, switchName)
	}
	if !slices.Contains(sc.Status.Driver.Capabilities, api.SwitchConfigCapabilityImport) {
		return fmt.Errorf("the switchlet of %s (version %q) does not report %s: it is older than the import, or runs without --switchlet-commands. Upgrade it, or start it with that flag",
			switchName, sc.Status.Driver.Version, api.SwitchConfigCapabilityImport)
	}
	return nil
}

// importCheck asks kube-apiserver with dry runs whether it accepts the
// objects. Nothing is stored.
type importCheck struct {
	ctx context.Context
	c   client.Client
	// forbidden is the first refusal for a lack of rights; the objects are
	// not checked then.
	forbidden error
}

func (k *importCheck) run(obj *unstructured.Unstructured, created bool) error {
	if k.forbidden != nil {
		return nil
	}
	// The answer is written into the object.
	obj = obj.DeepCopy()
	var err error
	if created {
		err = k.c.Create(k.ctx, obj, client.DryRunAll)
	} else {
		var patch []byte
		if patch, err = json.Marshal(map[string]any{"spec": obj.Object["spec"]}); err != nil {
			return err
		}
		err = k.c.Patch(k.ctx, obj, client.RawPatch(types.MergePatchType, patch), client.DryRunAll)
	}
	switch {
	case err == nil:
		return nil
	case apierrors.IsForbidden(err):
		k.forbidden = err
		return nil
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return importRefusal{err}
	case apierrors.IsAlreadyExists(err), apierrors.IsNotFound(err), apierrors.IsConflict(err):
		return fmt.Errorf("the objects in the cluster changed during the import, run it again: %w", err)
	}
	return fmt.Errorf("check %s %s against the cluster: %w", obj.GetKind(), obj.GetName(), err)
}

// printImport writes the manifests to out and everything else to stderr.
func printImport(out, stderr io.Writer, res *ImportResult, forbidden error) error {
	for n, obj := range res.Objects {
		raw, err := yaml.Marshal(obj.Object)
		if err != nil {
			return err
		}
		if n > 0 {
			raw = append([]byte("---\n"), raw...)
		}
		// A manifest that is cut must not pass for the whole.
		if _, err := out.Write(raw); err != nil {
			return err
		}
	}
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(stderr, format, args...) }
	p("%d objects printed, all with managementPolicy: Observe.\n", len(res.Objects))
	if forbidden != nil {
		p("\nNot checked against the cluster's API schema: %s\n", EscapeLine(forbidden.Error()))
	}
	if res.CommunitySecret != "" {
		namespace, name, _ := strings.Cut(res.CommunitySecret, "/")
		p("\nThe SNMP community is not shown. Create the Secret that the SwitchSystem refers to, with exactly the\ncommunity the switch has, before you set the object to Manage; FILE holds it without a newline at the end:\n  kubectl -n %s create secret generic %s --from-file=community=FILE\n",
			EscapeLine(namespace), EscapeLine(name))
	}
	if sets := importWholeSets(res); sets != "" {
		p("\nSet to Manage, %s must have everything of its kind that the switch has then:\n", sets)
		p("  SwitchSystem: all NTP servers, and the SNMP community and users. Check the community in the Secret.\n  SwitchManagement: all addresses of eth0.\n")
		p("Otherwise the switch refuses it with ForeignConflict and rolls the generation back; if it still\nholds the claim of such an object, it replaces its settings instead. Run the import again directly before,\nand compare.\n")
	}
	if len(res.Existing) > 0 {
		p("\nNot printed, because an object in the cluster is about it already (%d), compared with the switch:\n", len(res.Existing))
		for _, e := range res.Existing {
			p("  %s\n", EscapeLine(fmt.Sprintf("%s %s (managementPolicy %s)", e.Kind, e.Name, e.Policy)))
			if e.Same() {
				p("    no difference\n")
			}
			for _, l := range []struct {
				text   string
				fields []string
			}{{"another value on the switch", e.Differs}, {"only on the switch", e.OnlySwitch}, {"only in the object", e.OnlyObject}, {"not compared", e.NotCompared}} {
				if len(l.fields) > 0 {
					p("    %s: %s\n", l.text, EscapeLine(strings.Join(l.fields, ", ")))
				}
			}
		}
	}
	if len(res.Gaps) == 0 {
		if len(res.Existing) > 0 {
			p("\nThe switch reported nothing else. What the objects above do not describe is named with them.\n")
		} else {
			p("\nThe manifests cover the whole running configuration.\n")
		}
		return nil
	}
	p("\nConfiguration of the switch that is in no manifest. The operator leaves it as it is:\n")
	for _, g := range res.Gaps {
		var keys []string
		for _, k := range g.Keys {
			keys = append(keys, g.Table+"|"+k)
		}
		if g.Withheld > 0 {
			keys = append(keys, fmt.Sprintf("%s (%d rows, keys withheld)", g.Table, g.Withheld))
		}
		p("  %s", EscapeLine(strings.Join(keys, ", ")))
		if len(g.Fields) > 0 {
			p(": %s", EscapeLine(strings.Join(g.Fields, ", ")))
		}
		p("\n    %s\n", EscapeLine(g.Reason))
	}
	return nil
}

// importWholeSets names the printed objects of the kinds that declare a whole set of
// settings, and the existing ones that do not manage it yet.
func importWholeSets(res *ImportResult) string {
	var out []string
	wholeSet := func(kind string) bool { return kind == "SwitchSystem" || kind == "SwitchManagement" }
	for _, o := range res.Objects {
		if wholeSet(o.GetKind()) {
			out = append(out, o.GetKind()+" "+o.GetName())
		}
	}
	for _, e := range res.Existing {
		if wholeSet(e.Kind) && e.Policy == importPolicy {
			out = append(out, e.Kind+" "+e.Name)
		}
	}
	return EscapeLine(strings.Join(out, " or "))
}
