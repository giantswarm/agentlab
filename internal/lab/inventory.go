package lab

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/giantswarm/agentlab/internal/config"
)

// The inventory: what an installation's agents state is before a release
// step, recorded so the same command after the step (or after a rollback)
// can say what changed. The kagent database (the CNPG cluster kagent-pg)
// table by table, row by row under each table's primary key; the kagent and
// Substrate objects; the files on the actors' durable volumes on the node and
// the snapshot store's objects; and a backup taken before anything moves.

const (
	// cnpgClusterName is the platform's Postgres cluster of kagent and
	// Substrate.
	cnpgClusterName = "kagent-pg"
	// actorsDir is where atelet keeps the running actors' volumes on a node.
	actorsDir = "/var/lib/ate/actors"
	// inventoryBackupTimeout bounds the wait for an on-demand Backup.
	inventoryBackupTimeout = 10 * time.Minute
)

// inventoryGroups are the API groups whose objects the inventory dumps.
var inventoryGroups = []string{kagentAPIGroup, "ate.dev"}

// volatileTables are tables whose rows change on their own while the
// platform runs (leases, worker heartbeats, outbox partitions): the
// inventory counts them and compares nothing else.
var volatileTables = regexp.MustCompile(`^substrate\.public\.(leases|workers|worker_assignments|worker_outbox.*|changelog)$`)

// tableMapping maps a table of the earlier inventory to its name in a later
// one, for a step that renames tables ("db.schema.table" both sides). A
// table not listed is looked up by its own name.
var tableMapping = map[string]string{}

// InventoryOptions configures agentlab inventory.
type InventoryOptions struct {
	// Out is the inventory file; the object dumps and the backup go into
	// Out + ".d".
	Out string
	// Verify is an earlier inventory to compare the new one against.
	Verify string
}

// Inventory is what agentlab inventory writes.
type Inventory struct {
	Lab       string                                `json:"lab"`
	Kagent    string                                `json:"kagent"`
	Chart     string                                `json:"chart"`
	TakenAt   time.Time                             `json:"takenAt"`
	Databases map[string]map[string]*TableInventory `json:"databases"`
	Objects   []ObjectInventory                     `json:"objects"`
	Files     map[string]string                     `json:"files"`
	Snapshots map[string]string                     `json:"snapshots"`
	Backup    BackupRecord                          `json:"backup"`
	Notes     []string                              `json:"notes,omitempty"`
}

// TableInventory is one table: its row count, its columns and primary key,
// and each row's hash under its key (none for a volatile table).
type TableInventory struct {
	Count    int               `json:"count"`
	Columns  string            `json:"columns"`
	Key      string            `json:"key"`
	Volatile bool              `json:"volatile,omitempty"`
	Rows     map[string]string `json:"rows,omitempty"`
}

// ObjectInventory is one object of the inventory's groups.
type ObjectInventory struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	SpecHash   string `json:"specHash"`
	Dump       string `json:"dump"`
}

// BackupRecord is the backup taken with the inventory.
type BackupRecord struct {
	Method string            `json:"method"`
	Name   string            `json:"name,omitempty"`
	Phase  string            `json:"phase,omitempty"`
	Dumps  map[string]string `json:"dumps,omitempty"`
	Reason string            `json:"reason,omitempty"`
}

// InventoryCmd takes the inventory and writes it; with opts.Verify it then
// compares it with the earlier one and fails on a difference.
func InventoryCmd(cfg *config.Config, opts InventoryOptions) error {
	ctx := context.Background()
	inv, err := takeInventory(ctx, cfg, opts.Out)
	if err != nil {
		return err
	}
	if err := writeInventoryJSON(opts.Out, inv); err != nil {
		return err
	}
	fmt.Printf("inventory: %s (%d databases, %d objects, %d files, %d snapshot objects, backup %s %s)\n",
		opts.Out, len(inv.Databases), len(inv.Objects), len(inv.Files), len(inv.Snapshots), inv.Backup.Method, inv.Backup.Phase)
	if opts.Verify == "" {
		return nil
	}
	var before Inventory
	raw, err := os.ReadFile(opts.Verify) //nolint:gosec // a path the user names
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &before); err != nil {
		return fmt.Errorf("%s is not an inventory: %w", opts.Verify, err)
	}
	findings := compareInventories(&before, inv)
	for _, f := range findings {
		fmt.Println(f)
	}
	if n := countFindings(findings); n > 0 {
		return fmt.Errorf("%d differences against %s", n, opts.Verify)
	}
	fmt.Printf("PASS: no difference against %s\n", opts.Verify)
	return nil
}

func takeInventory(ctx context.Context, cfg *config.Config, out string) (*Inventory, error) {
	running, err := readKagentRunning()
	if err != nil {
		return nil, err
	}
	inv := &Inventory{Lab: cfg.ClusterName, Kagent: running.kagent, Chart: running.chart, TakenAt: time.Now().UTC(),
		Files: map[string]string{}, Snapshots: map[string]string{}}
	dir := out + ".d"
	ns, primary, err := cnpgPrimary(ctx)
	if err != nil {
		return nil, err
	}
	step("The databases of %s/%s (primary %s)", ns, cnpgClusterName, primary)
	if inv.Databases, err = inventoryDatabases(ctx, ns, primary); err != nil {
		return nil, err
	}
	step("The objects of %s", strings.Join(inventoryGroups, ", "))
	if inv.Objects, err = inventoryObjects(ctx, filepath.Join(dir, "objects")); err != nil {
		return nil, err
	}
	step("The actors' volumes on the nodes (%s)", actorsDir)
	if inv.Files, err = inventoryFiles(cfg); err != nil {
		return nil, err
	}
	step("The snapshot store's objects")
	if snapshots, err := inventorySnapshots(ctx); err != nil {
		inv.Notes = append(inv.Notes, "snapshot store not read: "+err.Error())
		note("snapshot store not read: %v", err)
	} else {
		inv.Snapshots = snapshots
	}
	step("A backup of %s", cnpgClusterName)
	if inv.Backup, err = inventoryBackup(ctx, ns, primary, filepath.Join(dir, "backup"), slices.Sorted(maps.Keys(inv.Databases))); err != nil {
		return nil, err
	}
	return inv, nil
}

// cnpgPrimary finds the kagent-pg Cluster and its primary pod.
func cnpgPrimary(ctx context.Context) (namespace, pod string, err error) {
	k, err := labKube()
	if err != nil {
		return "", "", err
	}
	list, err := k.dynamic.Resource(cnpgClusterGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", "", fmt.Errorf("listing CNPG Clusters: %w", err)
	}
	for _, c := range list.Items {
		if c.GetName() != cnpgClusterName {
			continue
		}
		primary, _, _ := unstructured.NestedString(c.Object, "status", "currentPrimary")
		if primary == "" {
			return "", "", fmt.Errorf("the CNPG Cluster %s/%s reports no primary", c.GetNamespace(), cnpgClusterName)
		}
		return c.GetNamespace(), primary, nil
	}
	return "", "", fmt.Errorf("no CNPG Cluster %s in the lab", cnpgClusterName)
}

var (
	cnpgClusterGVR = schema.GroupVersionResource{Group: cnpgGroup, Version: "v1", Resource: cnpgClustersResource}
	cnpgBackupGVR  = schema.GroupVersionResource{Group: cnpgGroup, Version: "v1", Resource: "backups"}
)

// CloudNativePG's API group, its Cluster resource and the keys of a Backup's
// spec.
const (
	cnpgGroup            = "postgresql.cnpg.io"
	cnpgClustersResource = "clusters"
	cnpgBackupCluster    = "cluster"
	cnpgBackupMethodKey  = "method"
)

// psql runs one query on the database through the primary's postgres
// container and returns its unaligned, tab-separated rows.
func psql(ctx context.Context, ns, pod, db, query string) ([][]string, error) {
	var out bytes.Buffer
	if err := podExec(ctx, ns, pod, "postgres", []string{"psql", "-X", "-At", "-F", "\t", "-v", "ON_ERROR_STOP=1", "-d", db, "-c", query}, &out); err != nil {
		return nil, err
	}
	var rows [][]string
	sc := bufio.NewScanner(&out)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		if line := sc.Text(); line != "" {
			rows = append(rows, strings.Split(line, "\t"))
		}
	}
	return rows, sc.Err()
}

// podExec runs cmd in the pod's container, its stdout into out.
func podExec(ctx context.Context, ns, pod, container string, cmd []string, out io.Writer) error {
	k, err := labKube()
	if err != nil {
		return err
	}
	req := k.clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: container, Command: cmd, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(k.cfg, "POST", req.URL())
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: out, Stderr: &stderr}); err != nil {
		return fmt.Errorf("%s in %s/%s: %w: %s", cmd[0], ns, pod, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// inventoryDatabases reads every user table of every database but postgres.
func inventoryDatabases(ctx context.Context, ns, pod string) (map[string]map[string]*TableInventory, error) {
	dbs, err := psql(ctx, ns, pod, "postgres", "select datname from pg_database where not datistemplate and datname <> 'postgres' order by 1")
	if err != nil {
		return nil, err
	}
	result := map[string]map[string]*TableInventory{}
	for _, row := range dbs {
		db := row[0]
		tables, err := psql(ctx, ns, pod, db, tablesQuery)
		if err != nil {
			return nil, err
		}
		result[db] = map[string]*TableInventory{}
		for _, t := range tables {
			name := t[0] + "." + t[1]
			ti := &TableInventory{Columns: t[2], Key: t[3], Volatile: volatileTables.MatchString(db + "." + name)}
			if ti.Rows, ti.Count, err = tableRows(ctx, ns, pod, db, t[0], t[1], ti.Key, ti.Volatile); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", db, name, err)
			}
			result[db][name] = ti
		}
		note("%s: %d tables", db, len(result[db]))
	}
	return result, nil
}

// tablesQuery lists a database's base tables (partitions' parents included,
// their leaves too) with their columns (name:type, in order) and primary
// key columns.
const tablesQuery = `select c.table_schema, c.table_name,
  string_agg(c.column_name || ':' || c.data_type, ',' order by c.ordinal_position),
  coalesce((select string_agg(k.column_name, ',' order by k.ordinal_position)
    from information_schema.table_constraints tc
    join information_schema.key_column_usage k on k.constraint_name = tc.constraint_name and k.table_schema = tc.table_schema and k.table_name = tc.table_name
    where tc.constraint_type = 'PRIMARY KEY' and tc.table_schema = c.table_schema and tc.table_name = c.table_name), '')
from information_schema.columns c
join information_schema.tables t on t.table_schema = c.table_schema and t.table_name = c.table_name and t.table_type = 'BASE TABLE'
where c.table_schema not in ('pg_catalog', 'information_schema')
group by c.table_schema, c.table_name order by 1, 2`

// tableRows hashes each row under its key: the primary key's columns, or
// the row's own hash for a table without one. A volatile table is counted
// only.
func tableRows(ctx context.Context, ns, pod, db, schemaName, table, key string, volatile bool) (map[string]string, int, error) {
	qualified := quoteIdent(schemaName) + "." + quoteIdent(table)
	if volatile {
		rows, err := psql(ctx, ns, pod, db, "select count(*) from only "+qualified)
		if err != nil {
			return nil, 0, err
		}
		n, _ := strconv.Atoi(rows[0][0])
		return nil, n, nil
	}
	keyExpr := "md5(row_to_json(t)::text)"
	if key != "" {
		var cols []string
		for _, c := range strings.Split(key, ",") {
			cols = append(cols, "t."+quoteIdent(c)+"::text")
		}
		keyExpr = "concat_ws('|', " + strings.Join(cols, ", ") + ")"
	}
	rows, err := psql(ctx, ns, pod, db, "select "+keyExpr+", md5(row_to_json(t)::text) from only "+qualified+" t")
	if err != nil {
		return nil, 0, err
	}
	hashes := make(map[string]string, len(rows))
	for _, r := range rows {
		if len(r) == 2 {
			hashes[r[0]] = r[1]
		}
	}
	return hashes, len(rows), nil
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// inventoryObjects dumps every object of the inventory's groups (metadata
// trimmed to what identifies it) into dir and hashes each spec.
func inventoryObjects(ctx context.Context, dir string) ([]ObjectInventory, error) {
	k, err := labKube()
	if err != nil {
		return nil, err
	}
	lists, err := k.clientset.Discovery().ServerPreferredResources()
	if err != nil && len(lists) == 0 {
		return nil, fmt.Errorf("discovery: %w", err)
	}
	var objects []ObjectInventory
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil || !slices.Contains(inventoryGroups, gv.Group) {
			continue
		}
		for _, r := range list.APIResources {
			if strings.Contains(r.Name, "/") || !slices.Contains(r.Verbs, "list") {
				continue
			}
			items, err := k.dynamic.Resource(gv.WithResource(r.Name)).List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, fmt.Errorf("listing %s: %w", r.Name, err)
			}
			for _, item := range items.Items {
				o, err := dumpObject(dir, item)
				if err != nil {
					return nil, err
				}
				objects = append(objects, o)
			}
		}
	}
	slices.SortFunc(objects, func(a, b ObjectInventory) int { return strings.Compare(objectKey(a), objectKey(b)) })
	note("%d objects", len(objects))
	return objects, nil
}

// objectKey identifies an object across a version change of its kind.
func objectKey(o ObjectInventory) string {
	group := o.APIVersion
	if i := strings.Index(group, "/"); i >= 0 {
		group = group[:i]
	}
	return group + "/" + o.Kind + "/" + o.Namespace + "/" + o.Name
}

func dumpObject(dir string, item unstructured.Unstructured) (ObjectInventory, error) {
	o := ObjectInventory{APIVersion: item.GetAPIVersion(), Kind: item.GetKind(), Namespace: item.GetNamespace(), Name: item.GetName(), UID: string(item.GetUID())}
	spec, _, _ := unstructured.NestedFieldNoCopy(item.Object, crSpec)
	o.SpecHash = jsonHash(spec)
	item.SetManagedFields(nil)
	item.SetResourceVersion("")
	raw, err := json.MarshalIndent(item.Object, "", "  ")
	if err != nil {
		return o, err
	}
	ns := o.Namespace
	if ns == "" {
		ns = "_cluster"
	}
	o.Dump = filepath.Join(dir, strings.ReplaceAll(o.APIVersion, "/", "_"), o.Kind, ns, o.Name+".json")
	if err := os.MkdirAll(filepath.Dir(o.Dump), 0o750); err != nil {
		return o, err
	}
	return o, os.WriteFile(o.Dump, append(raw, '\n'), 0o600)
}

// jsonHash is the SHA-256 of v's JSON (encoding/json sorts map keys).
func jsonHash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// inventoryFiles hashes every file under actorsDir on every node.
func inventoryFiles(cfg *config.Config) (map[string]string, error) {
	files := map[string]string{}
	for _, node := range labNodes(cfg) {
		out, err := outputQuiet(dockerBin, "exec", node, "sh", "-c", "test -d "+actorsDir+" || exit 0; find "+actorsDir+" -type f -print0 | xargs -0 -r sha256sum")
		if err != nil {
			return nil, fmt.Errorf("hashing %s on %s: %w", actorsDir, node, err)
		}
		for line := range strings.Lines(out) {
			sum, path, ok := strings.Cut(strings.TrimSpace(line), "  ")
			if ok {
				files[node+":"+path] = sum
			}
		}
	}
	note("%d files", len(files))
	return files, nil
}

// inventorySnapshots lists the snapshot store's objects with their ETags.
func inventorySnapshots(ctx context.Context) (map[string]string, error) {
	client, bucket, stop, err := organizationSnapshotClient(ctx)
	if err != nil {
		return nil, err
	}
	defer stop()
	objects := map[string]string{}
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			objects[aws.ToString(o.Key)] = fmt.Sprintf("%s %d", strings.Trim(aws.ToString(o.ETag), `"`), aws.ToInt64(o.Size))
		}
	}
	note("%d objects in %s", len(objects), bucket)
	return objects, nil
}

// inventoryBackup takes a CNPG Backup of the cluster when the Cluster
// configures a backup method and waits for it to complete; otherwise it
// dumps each database with pg_dump (custom format) into dir.
func inventoryBackup(ctx context.Context, ns, primary, dir string, dbs []string) (BackupRecord, error) {
	k, err := labKube()
	if err != nil {
		return BackupRecord{}, err
	}
	cluster, err := k.dynamic.Resource(cnpgClusterGVR).Namespace(ns).Get(ctx, cnpgClusterName, metav1.GetOptions{})
	if err != nil {
		return BackupRecord{}, err
	}
	if method := cnpgBackupMethod(cluster); method != "" {
		return cnpgBackup(ctx, ns, method)
	}
	rec := BackupRecord{Method: "pg_dump", Phase: "completed", Dumps: map[string]string{},
		Reason: "the Cluster configures no backup method (no spec.backup, no barman plugin): a logical dump instead"}
	note("%s", rec.Reason)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return rec, err
	}
	for _, db := range dbs {
		path := filepath.Join(dir, db+".dump")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // the inventory's own directory
		if err != nil {
			return rec, err
		}
		h := sha256.New()
		err = podExec(ctx, ns, primary, "postgres", []string{"pg_dump", "-Fc", "-d", db}, io.MultiWriter(f, h))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return rec, fmt.Errorf("pg_dump %s: %w", db, err)
		}
		rec.Dumps[db] = path + " sha256:" + hex.EncodeToString(h.Sum(nil))
	}
	return rec, nil
}

// cnpgBackupMethod is the Backup method the Cluster supports: "plugin" for
// the barman cloud plugin, "barmanObjectStore" for the in-tree one, "".
func cnpgBackupMethod(cluster *unstructured.Unstructured) string {
	plugins, _, _ := unstructured.NestedSlice(cluster.Object, crSpec, "plugins")
	for _, p := range plugins {
		if m, ok := p.(map[string]any); ok && strings.Contains(fmt.Sprint(m[nameKey]), "barman") {
			return "plugin"
		}
	}
	if store, _, _ := unstructured.NestedMap(cluster.Object, crSpec, "backup", "barmanObjectStore"); store != nil {
		return "barmanObjectStore"
	}
	return ""
}

func cnpgBackup(ctx context.Context, ns, method string) (BackupRecord, error) {
	k, err := labKube()
	if err != nil {
		return BackupRecord{}, err
	}
	name := cnpgClusterName + "-inventory-" + time.Now().UTC().Format("20060102-150405")
	spec := map[string]any{cnpgBackupCluster: map[string]any{nameKey: cnpgClusterName}, cnpgBackupMethodKey: method}
	if method == "plugin" {
		spec["pluginConfiguration"] = map[string]any{nameKey: "barman-cloud.cloudnative-pg.io"}
	}
	backup := &unstructured.Unstructured{Object: map[string]any{crSpec: spec}}
	backup.SetAPIVersion(cnpgGroup + "/v1")
	backup.SetKind("Backup")
	backup.SetName(name)
	backup.SetNamespace(ns)
	if _, err := k.dynamic.Resource(cnpgBackupGVR).Namespace(ns).Create(ctx, backup, metav1.CreateOptions{}); err != nil {
		return BackupRecord{}, fmt.Errorf("creating Backup %s: %w", name, err)
	}
	rec := BackupRecord{Method: method, Name: name}
	deadline := time.Now().Add(inventoryBackupTimeout)
	for time.Now().Before(deadline) {
		got, err := k.dynamic.Resource(cnpgBackupGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			rec.Phase, _, _ = unstructured.NestedString(got.Object, "status", "phase")
			switch rec.Phase {
			case "completed":
				return rec, nil
			case "failed":
				msg, _, _ := unstructured.NestedString(got.Object, "status", "error")
				return rec, fmt.Errorf("backup %s failed: %s", name, msg)
			}
		}
		time.Sleep(5 * time.Second)
	}
	return rec, fmt.Errorf("backup %s not completed within %s (phase %q)", name, inventoryBackupTimeout, rec.Phase)
}

// Finding severities.
const (
	findingDiff = "DIFF"
	findingInfo = "INFO"
)

// compareInventories lists what differs between two inventories. A table
// whose columns changed is reported as such and compared by count and key
// only: its rows' hashes cannot match across a schema change, and the
// change is the finding, never a silent pass.
func compareInventories(before, after *Inventory) []string {
	var out []string
	add := func(sev, format string, a ...any) { out = append(out, sev+": "+fmt.Sprintf(format, a...)) }
	for _, db := range slices.Sorted(maps.Keys(before.Databases)) {
		for _, name := range slices.Sorted(maps.Keys(before.Databases[db])) {
			old := before.Databases[db][name]
			id := db + "." + name
			target := id
			if mapped, ok := tableMapping[id]; ok {
				target = mapped
			}
			tdb, tname, _ := strings.Cut(target, ".")
			cur := after.Databases[tdb][tname]
			switch {
			case old.Volatile:
				continue
			case cur == nil:
				add(findingDiff, "table %s is gone", id)
				continue
			case old.Columns != cur.Columns:
				add(findingDiff, "table %s changed its columns (%s -> %s): compared by key only", id, old.Columns, cur.Columns)
				compareKeys(id, old, cur, add)
				continue
			}
			compareRows(id, old, cur, add)
		}
	}
	afterObjects := map[string]ObjectInventory{}
	for _, o := range after.Objects {
		afterObjects[objectKey(o)] = o
	}
	for _, o := range before.Objects {
		cur, ok := afterObjects[objectKey(o)]
		switch {
		case !ok:
			add(findingDiff, "object %s is gone", objectKey(o))
		case cur.UID != o.UID:
			add(findingDiff, "object %s was recreated (uid %s -> %s)", objectKey(o), o.UID, cur.UID)
		case cur.SpecHash != o.SpecHash && cur.APIVersion != o.APIVersion:
			add(findingDiff, "object %s spec differs, served as %s now (was %s): compare %s with %s", objectKey(o), cur.APIVersion, o.APIVersion, o.Dump, cur.Dump)
		case cur.SpecHash != o.SpecHash:
			add(findingDiff, "object %s spec changed: compare %s with %s", objectKey(o), o.Dump, cur.Dump)
		}
	}
	compareMaps("file", before.Files, after.Files, add)
	compareMaps("snapshot object", before.Snapshots, after.Snapshots, add)
	return out
}

func compareKeys(id string, old, cur *TableInventory, add func(string, string, ...any)) {
	if old.Count != cur.Count {
		add(findingDiff, "table %s holds %d rows, was %d", id, cur.Count, old.Count)
	}
	for _, k := range slices.Sorted(maps.Keys(old.Rows)) {
		if _, ok := cur.Rows[k]; !ok {
			add(findingDiff, "table %s lost the row %s", id, k)
		}
	}
}

func compareRows(id string, old, cur *TableInventory, add func(string, string, ...any)) {
	for _, k := range slices.Sorted(maps.Keys(old.Rows)) {
		h, ok := cur.Rows[k]
		switch {
		case !ok:
			add(findingDiff, "table %s lost the row %s", id, k)
		case h != old.Rows[k]:
			add(findingDiff, "table %s changed the row %s", id, k)
		}
	}
	if extra := len(cur.Rows) - len(old.Rows); extra > 0 {
		add(findingInfo, "table %s holds %d rows more than before", id, extra)
	}
}

func compareMaps(what string, before, after map[string]string, add func(string, string, ...any)) {
	for _, k := range slices.Sorted(maps.Keys(before)) {
		v, ok := after[k]
		switch {
		case !ok:
			add(findingDiff, "%s %s is gone", what, k)
		case v != before[k]:
			add(findingDiff, "%s %s changed", what, k)
		}
	}
}

// countFindings counts the differences, not the information lines.
func countFindings(findings []string) int {
	n := 0
	for _, f := range findings {
		if strings.HasPrefix(f, findingDiff+":") {
			n++
		}
	}
	return n
}

func writeInventoryJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}
