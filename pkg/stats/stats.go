package stats

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jedib0t/go-pretty/table"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/nfyxhan/kubewatch/pkg/manager"
	"github.com/nfyxhan/kubewatch/pkg/utils"
)

type Options struct {
	Kubeconfig     string
	GroupVersion   string
	Kinds          string
	ExcludeKinds   string
	Namespace      string
	IncludeCluster bool
	Watch          bool
	Interval       time.Duration
	Output         string
}

type KindStat struct {
	Kind       string `json:"kind"`
	Namespaced bool   `json:"namespaced"`
	Objects    int    `json:"objects"`
	Error      string `json:"error,omitempty"`
}

type Report struct {
	GroupVersion string     `json:"groupVersion"`
	Namespace    string     `json:"namespace,omitempty"`
	Kinds        int        `json:"kinds"`
	Objects      int        `json:"objects"`
	Items        []KindStat `json:"items"`
}

func Run(ctx context.Context, opt Options, w io.Writer) error {
	if w == nil {
		w = os.Stdout
	}
	if opt.GroupVersion == "" {
		return fmt.Errorf("group-version is required")
	}
	if opt.Interval <= 0 {
		opt.Interval = 5 * time.Second
	}
	output := strings.ToLower(strings.TrimSpace(opt.Output))
	if output == "" {
		output = "table"
	}
	if output != "table" && output != "json" {
		return fmt.Errorf("unsupported output %q", opt.Output)
	}

	if strings.TrimSpace(opt.Kubeconfig) != "" {
		utils.Kubeconfig = opt.Kubeconfig
	}
	restCfg, err := manager.Config{}.GetKubeConfig()
	if err != nil {
		return err
	}
	sc := manager.NewSchemeClient(restCfg)
	listables, err := manager.SelectListableObjects(ctx, sc, manager.SelectListableOptions{
		GroupVersion:   opt.GroupVersion,
		Kinds:          manager.SplitCSV(opt.Kinds),
		ExcludeKinds:   manager.SplitCSV(opt.ExcludeKinds),
		Namespace:      opt.Namespace,
		IncludeCluster: opt.IncludeCluster,
	})
	if err != nil {
		return err
	}

	objects := make([]manager.SchemeObject, 0, len(listables))
	for _, o := range listables {
		objects = append(objects, o.SchemeObject)
	}

	events := make(chan struct{}, 1)
	notify := func() {
		select {
		case events <- struct{}{}:
		default:
		}
	}
	eventHandler := &handler.Funcs{
		CreateFunc: func(e event.CreateEvent, q workqueue.RateLimitingInterface) { notify() },
		UpdateFunc: func(e event.UpdateEvent, q workqueue.RateLimitingInterface) { notify() },
		DeleteFunc: func(e event.DeleteEvent, q workqueue.RateLimitingInterface) { notify() },
	}

	cache, err := manager.NewInformerCache(ctx, manager.InformerOptions{
		RestConfig:         restCfg,
		SchemeClient:       sc,
		Objects:            objects,
		Namespace:          opt.Namespace,
		MetricsBindAddress: "0",
		EventHandler:       eventHandler,
		MetadataOnly:       true,
		OnChange:           notify,
	})
	if err != nil {
		return err
	}
	if err := cache.Start(ctx); err != nil {
		return err
	}

	printOnce := func() error {
		report, hasErr := collect(ctx, cache.Client, listables, opt)
		if err := writeReport(w, report, output); err != nil {
			return err
		}
		if hasErr {
			return fmt.Errorf("some kinds failed to list")
		}
		return nil
	}

	var lastErr error
	if err := printOnce(); err != nil {
		if !opt.Watch {
			return err
		}
		lastErr = err
	}
	if !opt.Watch {
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return firstErr(lastErr, ctx.Err())
		case <-events:
			if err := waitSettle(ctx, events, opt.Interval); err != nil {
				return firstErr(lastErr, err)
			}
			if err := printOnce(); err != nil {
				lastErr = err
			} else {
				lastErr = nil
			}
		}
	}
}

func collect(ctx context.Context, cli client.Client, listables []manager.ListableObject, opt Options) (Report, bool) {
	items := make([]KindStat, 0, len(listables))
	total := 0
	hasErr := false
	for _, o := range listables {
		st := KindStat{Kind: o.Kind, Namespaced: o.Namespaced}
		list := newMetadataListFor(o)
		opts := []client.ListOption{}
		if opt.Namespace != "" && o.Namespaced {
			opts = append(opts, client.InNamespace(opt.Namespace))
		}
		if err := cli.List(ctx, list, opts...); err != nil {
			st.Error = err.Error()
			hasErr = true
		} else {
			st.Objects = len(list.Items)
			total += st.Objects
		}
		items = append(items, st)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Kind < items[j].Kind })
	return Report{
		GroupVersion: opt.GroupVersion,
		Namespace:    opt.Namespace,
		Kinds:        len(items),
		Objects:      total,
		Items:        items,
	}, hasErr
}

func newMetadataListFor(o manager.ListableObject) *metav1.PartialObjectMetadataList {
	list := &metav1.PartialObjectMetadataList{}
	gvk := objectGVK(o)
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   gvk.Group,
		Version: gvk.Version,
		Kind:    gvk.Kind + "List",
	})
	return list
}

func objectGVK(o manager.ListableObject) schema.GroupVersionKind {
	if u, ok := o.Object.(*unstructured.Unstructured); ok {
		return u.GroupVersionKind()
	}
	return schema.FromAPIVersionAndKind("", o.Kind)
}

func writeReport(w io.Writer, report Report, output string) error {
	if output == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	t := table.NewWriter()
	t.SetOutputMirror(w)
	t.AppendHeader(table.Row{"KIND", "NAMESPACED", "OBJECTS", "ERROR"})
	for _, item := range report.Items {
		t.AppendRow(table.Row{item.Kind, item.Namespaced, item.Objects, item.Error})
	}
	t.AppendFooter(table.Row{"TOTAL", report.Kinds, report.Objects, ""})
	t.Render()
	return nil
}

func waitSettle(ctx context.Context, events <-chan struct{}, interval time.Duration) error {
	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-events:
			timer.Stop()
			continue
		case <-timer.C:
			return nil
		}
	}
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil && err != context.Canceled && err != context.DeadlineExceeded {
			return err
		}
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
