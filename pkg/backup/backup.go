package backup

import (
	"context"
	"fmt"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/nfyxhan/kubewatch/pkg/manager"
	"github.com/nfyxhan/kubewatch/pkg/utils"
)

const (
	backupAnnotation = "kubewatch.nfyxhan.github.io/backup"
	backupValue      = "true"
)

type Options struct {
	Kubeconfig     string
	DestKubeconfig string
	GroupVersion   string
	Kinds          string
	Namespace      string
	GroupReplace   string
	DestQPS        float32
	DestBurst      int
	DryRun         bool
}

type resourceSpec struct {
	gvr        schema.GroupVersionResource
	dest       schema.GroupVersionResource
	kind       string
	keepStatus bool
}

type reconciler struct {
	client   client.Client
	dest     client.Client
	spec     resourceSpec
	oldGroup string
	newGroup string
	replace  bool
	dryRun   bool
}

func Run(ctx context.Context, opt Options) error {
	if opt.GroupVersion == "" {
		return fmt.Errorf("group-version is required")
	}
	if opt.DestKubeconfig == "" {
		return fmt.Errorf("dest-kubeconfig is required")
	}
	oldGroup, newGroup, replace, err := parseGroupReplace(opt.GroupReplace)
	if err != nil {
		return err
	}
	srcCfg, err := loadConfig(opt.Kubeconfig)
	if err != nil {
		return err
	}
	destCfg, err := loadConfig(opt.DestKubeconfig)
	if err != nil {
		return err
	}
	srcCfg.QPS, srcCfg.Burst = 50, 100
	destCfg.QPS = opt.DestQPS
	destCfg.Burst = opt.DestBurst
	specs, err := selectResources(ctx, rest.CopyConfig(srcCfg), opt.GroupVersion, splitList(opt.Kinds), opt.Namespace, oldGroup, newGroup, replace)
	if err != nil {
		return err
	}
	srcMgr, err := ctrl.NewManager(srcCfg, ctrl.Options{
		Scheme:             runtime.NewScheme(),
		MetricsBindAddress: "0",
		Namespace:          opt.Namespace,
	})
	if err != nil {
		return err
	}
	destMgr, err := ctrl.NewManager(destCfg, ctrl.Options{
		Scheme:             runtime.NewScheme(),
		MetricsBindAddress: "0",
		Namespace:          opt.Namespace,
	})
	if err != nil {
		return err
	}
	if opt.DryRun {
		fmt.Println("dry-run")
	}
	for _, spec := range specs {
		spec := spec
		line := spec.gvr.Resource
		if spec.dest != spec.gvr {
			line = spec.gvr.Resource + " -> " + spec.dest.Group + "/" + spec.dest.Version
		}
		fmt.Printf("backup %s\n", line)
		srcObj := &unstructured.Unstructured{}
		srcObj.SetGroupVersionKind(schema.GroupVersionKind{Group: spec.gvr.Group, Version: spec.gvr.Version, Kind: spec.kind})
		destObj := &unstructured.Unstructured{}
		destObj.SetGroupVersionKind(schema.GroupVersionKind{Group: spec.dest.Group, Version: spec.dest.Version, Kind: spec.kind})
		if _, err := destMgr.GetCache().GetInformer(ctx, destObj); err != nil {
			return err
		}
		rec := &reconciler{
			client:   srcMgr.GetClient(),
			dest:     destMgr.GetClient(),
			spec:     spec,
			oldGroup: oldGroup,
			newGroup: newGroup,
			replace:  replace,
			dryRun:   opt.DryRun,
		}
		if err := ctrl.NewControllerManagedBy(srcMgr).
			Named(spec.gvr.Resource).
			For(srcObj, builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					oldObj, ok1 := e.ObjectOld.(*unstructured.Unstructured)
					newObj, ok2 := e.ObjectNew.(*unstructured.Unstructured)
					if !ok1 || !ok2 {
						return true
					}
					return !backupEqual(oldObj, newObj, spec.keepStatus, oldGroup, newGroup, replace)
				},
			})).
			Complete(rec); err != nil {
			return err
		}
	}
	go func() {
		if err := destMgr.Start(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "dest manager: %v\n", err)
		}
	}()
	if !destMgr.GetCache().WaitForCacheSync(ctx) {
		return fmt.Errorf("dest cache not sync")
	}
	return srcMgr.Start(ctx)
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	src := &unstructured.Unstructured{}
	src.SetGroupVersionKind(schema.GroupVersionKind{Group: r.spec.gvr.Group, Version: r.spec.gvr.Version, Kind: r.spec.kind})
	err := r.client.Get(ctx, req.NamespacedName, src)
	if apierrors.IsNotFound(err) {
		err = r.remove(ctx, req.NamespacedName)
	} else if err == nil {
		err = r.upsert(ctx, src)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "backup %s %s: %v\n", r.spec.gvr.Resource, requestKey(req.NamespacedName), err)
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

func (r *reconciler) destObject() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: r.spec.dest.Group, Version: r.spec.dest.Version, Kind: r.spec.kind})
	return obj
}

func (r *reconciler) upsert(ctx context.Context, src *unstructured.Unstructured) error {
	obj := prepare(src, r.spec.keepStatus, r.oldGroup, r.newGroup, r.replace)
	key := client.ObjectKey{Namespace: obj.GetNamespace(), Name: obj.GetName()}
	existing := r.destObject()
	err := r.dest.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		if r.dryRun {
			fmt.Printf("dry-run create %s %s\n", r.spec.gvr.Resource, itemKey(obj))
			return nil
		}
		err = r.dest.Create(ctx, obj)
		if apierrors.IsAlreadyExists(err) {
			existing = r.destObject()
			err = r.dest.Get(ctx, key, existing)
		} else {
			if err == nil {
				fmt.Printf("create %s %s\n", r.spec.gvr.Resource, itemKey(obj))
			}
			return err
		}
	}
	if err != nil {
		return err
	}
	if !marked(existing) {
		fmt.Printf("skip %s %s\n", r.spec.gvr.Resource, itemKey(obj))
		return nil
	}
	if samePayload(obj, existing, r.spec.keepStatus) {
		return nil
	}
	if r.dryRun {
		fmt.Printf("dry-run update %s %s\n", r.spec.gvr.Resource, itemKey(obj))
		return nil
	}
	obj.SetResourceVersion(existing.GetResourceVersion())
	err = r.dest.Update(ctx, obj)
	if apierrors.IsConflict(err) {
		existing = r.destObject()
		err = r.dest.Get(ctx, key, existing)
		if err != nil {
			return err
		}
		if !marked(existing) {
			fmt.Printf("skip %s %s\n", r.spec.gvr.Resource, itemKey(obj))
			return nil
		}
		if samePayload(obj, existing, r.spec.keepStatus) {
			return nil
		}
		obj.SetResourceVersion(existing.GetResourceVersion())
		err = r.dest.Update(ctx, obj)
	}
	if err == nil {
		fmt.Printf("update %s %s\n", r.spec.gvr.Resource, itemKey(obj))
	}
	return err
}

func (r *reconciler) remove(ctx context.Context, key types.NamespacedName) error {
	existing := r.destObject()
	err := r.dest.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !marked(existing) {
		fmt.Printf("skip %s %s\n", r.spec.gvr.Resource, requestKey(key))
		return nil
	}
	if r.dryRun {
		fmt.Printf("dry-run delete %s %s\n", r.spec.gvr.Resource, requestKey(key))
		return nil
	}
	err = r.dest.Delete(ctx, existing)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err == nil {
		fmt.Printf("delete %s %s\n", r.spec.gvr.Resource, requestKey(key))
	}
	return err
}

func prepare(src *unstructured.Unstructured, keepStatus bool, oldGroup, newGroup string, replace bool) *unstructured.Unstructured {
	obj := src.DeepCopy()
	obj.SetResourceVersion("")
	obj.SetUID("")
	obj.SetManagedFields(nil)
	if !keepStatus {
		unstructured.RemoveNestedField(obj.Object, "status")
	}
	if replace {
		gv, err := schema.ParseGroupVersion(obj.GetAPIVersion())
		if err == nil && gv.Group == oldGroup {
			gv.Group = newGroup
			obj.SetAPIVersion(gv.String())
		}
	}
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	} else {
		ann = copyMap(ann)
	}
	ann[backupAnnotation] = backupValue
	obj.SetAnnotations(ann)
	return obj
}

func marked(obj metav1.Object) bool {
	return obj.GetAnnotations()[backupAnnotation] == backupValue
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func itemKey(obj *unstructured.Unstructured) string {
	if ns := obj.GetNamespace(); ns != "" {
		return ns + "/" + obj.GetName()
	}
	return obj.GetName()
}

func requestKey(key types.NamespacedName) string {
	if key.Namespace != "" {
		return key.Namespace + "/" + key.Name
	}
	return key.Name
}

func backupEqual(oldObj, newObj *unstructured.Unstructured, keepStatus bool, oldGroup, newGroup string, replace bool) bool {
	left := view(prepare(oldObj, keepStatus, oldGroup, newGroup, replace), true)
	right := view(prepare(newObj, keepStatus, oldGroup, newGroup, replace), true)
	return equality.Semantic.DeepEqual(left.Object, right.Object)
}

func samePayload(desired, current *unstructured.Unstructured, keepStatus bool) bool {
	return equality.Semantic.DeepEqual(view(desired, keepStatus).Object, view(current, keepStatus).Object)
}

func view(obj *unstructured.Unstructured, keepStatus bool) *unstructured.Unstructured {
	out := obj.DeepCopy()
	out.SetResourceVersion("")
	out.SetUID("")
	out.SetManagedFields(nil)
	out.SetGeneration(0)
	out.SetCreationTimestamp(metav1.Time{})
	if !keepStatus {
		unstructured.RemoveNestedField(out.Object, "status")
	}
	return out
}

func selectResources(ctx context.Context, cfg *rest.Config, groupVersion string, kinds []string, namespace, oldGroup, newGroup string, replace bool) ([]resourceSpec, error) {
	list, err := manager.NewSchemeClient(cfg).ListApiResources(ctx, groupVersion)
	if err != nil {
		return nil, err
	}
	gvText := list.GroupVersion
	if gvText == "" {
		gvText = groupVersion
	}
	gv, err := schema.ParseGroupVersion(gvText)
	if err != nil {
		return nil, err
	}
	statusResource := map[string]bool{}
	for _, item := range list.APIResources {
		parent := strings.TrimSuffix(item.Name, "/status")
		if parent != item.Name && !strings.Contains(parent, "/") {
			statusResource[parent] = true
		}
	}
	explicit := len(kinds) > 0
	matched := map[string]bool{}
	seen := map[string]bool{}
	out := make([]resourceSpec, 0)
	for _, item := range list.APIResources {
		if strings.Contains(item.Name, "/") || seen[item.Name] {
			continue
		}
		if explicit {
			hit := false
			for _, kind := range kinds {
				if resourceMatches(item, kind) {
					hit = true
					matched[kind] = true
				}
			}
			if !hit {
				continue
			}
		} else if !hasVerb(item, "list") || !hasVerb(item, "watch") {
			continue
		}
		if namespace != "" && !item.Namespaced {
			if explicit {
				return nil, fmt.Errorf("%s is cluster-scoped", item.Kind)
			}
			continue
		}
		seen[item.Name] = true
		group, version := gv.Group, gv.Version
		if item.Group != "" {
			group = item.Group
		}
		if item.Version != "" {
			version = item.Version
		}
		gvr := schema.GroupVersionResource{Group: group, Version: version, Resource: item.Name}
		dest := gvr
		if replace && group == oldGroup {
			dest.Group = newGroup
		}
		out = append(out, resourceSpec{
			gvr:        gvr,
			dest:       dest,
			kind:       item.Kind,
			keepStatus: !statusResource[item.Name],
		})
	}
	if explicit {
		missing := make([]string, 0)
		for _, kind := range kinds {
			if !matched[kind] {
				missing = append(missing, kind)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("kind not found: %s", strings.Join(missing, ","))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no resources to backup")
	}
	return out, nil
}

func resourceMatches(item metav1.APIResource, token string) bool {
	if strings.EqualFold(item.Kind, token) || strings.EqualFold(item.Name, token) || strings.EqualFold(item.SingularName, token) {
		return true
	}
	for _, short := range item.ShortNames {
		if strings.EqualFold(short, token) {
			return true
		}
	}
	return false
}

func hasVerb(item metav1.APIResource, verb string) bool {
	for _, v := range item.Verbs {
		if v == verb {
			return true
		}
	}
	return false
}

func splitList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func parseGroupReplace(s string) (string, string, bool, error) {
	if s == "" {
		return "", "", false, nil
	}
	i := strings.Index(s, "=")
	if i < 0 {
		return "", "", false, fmt.Errorf("group-replace must be old=new")
	}
	return s[:i], s[i+1:], true, nil
}

func loadConfig(path string) (*rest.Config, error) {
	path = utils.ExpandHome(path)
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if path != "" {
		rules.ExplicitPath = path
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
}
