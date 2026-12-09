package cmd

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/nfyxhan/kubewatch/pkg/completion"
	"github.com/nfyxhan/kubewatch/pkg/manager"
	"github.com/nfyxhan/kubewatch/pkg/stats"
	"github.com/nfyxhan/kubewatch/pkg/utils"
)

func init() {
	var opt stats.Options
	statsCmd := &cobra.Command{
		Use:   "stats",
		Short: "Count listable resources under one group-version using metadata-only cache",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			opt.Kubeconfig = utils.Kubeconfig
			return stats.Run(ctx, opt, cmd.OutOrStdout())
		},
	}
	statsCmd.Flags().StringVarP(&opt.GroupVersion, "group-version", "g", "", "group version")
	statsCmd.Flags().StringVarP(&opt.Kinds, "kind", "k", "", "kinds, comma separated; empty means all listable")
	statsCmd.Flags().StringVar(&opt.ExcludeKinds, "exclude-kind", "", "kinds to exclude, comma separated")
	statsCmd.Flags().StringVarP(&opt.Namespace, "namespace", "n", "", "exact namespace; empty means all namespaces")
	statsCmd.Flags().BoolVar(&opt.IncludeCluster, "include-cluster", false, "when -n is set, also count cluster-scoped resources")
	statsCmd.Flags().BoolVar(&opt.Watch, "watch", false, "keep running and refresh on resource events")
	statsCmd.Flags().DurationVar(&opt.Interval, "interval", 5*time.Second, "event throttle window for --watch")
	statsCmd.Flags().StringVarP(&opt.Output, "output", "o", "table", "output format: table|json")
	_ = statsCmd.MarkFlagRequired("group-version")
	complete := func(f func(ctx context.Context, config manager.Config) ([]string, error), directive cobra.ShellCompDirective) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			mgrConfig.GroupVersion = opt.GroupVersion
			mgrConfig.Objects = opt.Kinds
			return makeCobraFunc(directive, f)(cmd, args, toComplete)
		}
	}
	statsCmd.RegisterFlagCompletionFunc("group-version", complete(completion.GroupVersionComplitionFunc, cobra.ShellCompDirectiveNoFileComp))
	statsCmd.RegisterFlagCompletionFunc("kind", complete(completion.KindComplitionFunc, cobra.ShellCompDirectiveNoSpace))
	statsCmd.RegisterFlagCompletionFunc("exclude-kind", complete(completion.KindComplitionFunc, cobra.ShellCompDirectiveNoSpace))
	rootCmd.AddCommand(statsCmd)
}
