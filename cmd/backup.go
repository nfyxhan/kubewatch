package cmd

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/nfyxhan/kubewatch/pkg/backup"
	"github.com/nfyxhan/kubewatch/pkg/completion"
	"github.com/nfyxhan/kubewatch/pkg/manager"
	"github.com/nfyxhan/kubewatch/pkg/utils"
)

func init() {
	var opt backup.Options
	backupCmd := &cobra.Command{
		Use:   "backup",
		Short: "Backup one cluster group-version to another cluster",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			opt.Kubeconfig = utils.Kubeconfig
			return backup.Run(ctx, opt)
		},
	}
	backupCmd.Flags().StringVar(&opt.DestKubeconfig, "dest-kubeconfig", "", "dest cluster kubeconfig")
	backupCmd.Flags().StringVarP(&opt.GroupVersion, "group-version", "g", "", "group version")
	backupCmd.Flags().StringVarP(&opt.Kinds, "kind", "k", "", "kinds, comma separated; empty means all")
	backupCmd.Flags().StringVar(&opt.ExcludeKinds, "exclude-kind", "", "kinds to exclude, comma separated")
	backupCmd.Flags().StringVarP(&opt.Namespace, "namespace", "n", "", "exact namespace; empty means all namespaces")
	backupCmd.Flags().StringVarP(&opt.Selector, "selector", "l", "", "source label selector")
	backupCmd.Flags().StringVar(&opt.Names, "name", "", "source name substrings, comma separated")
	backupCmd.Flags().StringVar(&opt.ExcludeNames, "exclude-name", "", "exact source names to exclude, comma separated")
	backupCmd.Flags().StringVar(&opt.GroupReplace, "group-replace", "", "replace apiVersion group, old=new")
	backupCmd.Flags().Float32Var(&opt.DestQPS, "dest-qps", 50, "dest client qps")
	backupCmd.Flags().IntVar(&opt.DestBurst, "dest-burst", 100, "dest client burst")
	backupCmd.Flags().BoolVar(&opt.DryRun, "dry-run", false, "print dest actions without writing")
	_ = backupCmd.MarkFlagRequired("dest-kubeconfig")
	_ = backupCmd.MarkFlagRequired("group-version")
	complete := func(f func(ctx context.Context, config manager.Config) ([]string, error), directive cobra.ShellCompDirective) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			mgrConfig.GroupVersion = opt.GroupVersion
			mgrConfig.Objects = opt.Kinds
			return makeCobraFunc(directive, f)(cmd, args, toComplete)
		}
	}
	backupCmd.RegisterFlagCompletionFunc("group-version", complete(completion.GroupVersionComplitionFunc, cobra.ShellCompDirectiveNoFileComp))
	backupCmd.RegisterFlagCompletionFunc("kind", complete(completion.KindComplitionFunc, cobra.ShellCompDirectiveNoSpace))
	backupCmd.RegisterFlagCompletionFunc("exclude-kind", complete(completion.KindComplitionFunc, cobra.ShellCompDirectiveNoSpace))
	rootCmd.AddCommand(backupCmd)
}
