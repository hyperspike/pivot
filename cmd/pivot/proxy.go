package main

import (
	"context"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"hyperspike.io/pivot/internal/kubernetes"
	"hyperspike.io/pivot/internal/proxy"
)

var proxyCmd = &cobra.Command{
	Use:   "proxy",
	Short: "proxy a service",
	Long: `pivot proxy forwards localhost:3000 to the forge's pod, so the forge is at
https://localhost:3000. It finds the Forge pivot run created in --namespace:
forgejo-0 or gitea-0, or gitea-0 on a cluster bootstrapped by pivot v0.6.0 or
earlier. --name forwards to another pod.`,
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.TODO()
		log := getLogger(cmd)
		namespace := viper.GetString("POD_NAMESPACE")
		pod := viper.GetString("POD_NAME")
		if pod == "" {
			k8s, err := kubernetes.NewK8s(ctx, log, viper.GetString("PIVOT_CONTEXT"), namespace, false)
			if err != nil {
				log.Fatalw("failed to create k8s", "error", err)
			}
			if _, err := k8s.FindForge(); err != nil {
				log.Fatalw("can't find the forge to proxy; pass --name for its pod", "error", err)
			}
			pod = k8s.ForgePod()
		}
		forwarder, err := proxy.NewForwarder(ctx, log, viper.GetString("PIVOT_CONTEXT"))
		if err != nil {
			panic(err)
		}
		if err := forwarder.ForwardPorts(pod, namespace, viper.GetString("POD_PORT")); err != nil {
			panic(err)
		}
	},
}

func init() {
	viper.AutomaticEnv()
	proxyCmd.Flags().String("name", "", "name of the pod to proxy (default: the forge's)")
	if err := viper.BindPFlag("POD_NAME", proxyCmd.Flags().Lookup("name")); err != nil {
		panic(err)
	}
	proxyCmd.Flags().String("namespace", kubernetes.DefaultNamespace, "namespace of the pod to proxy")
	if err := viper.BindPFlag("POD_NAMESPACE", proxyCmd.Flags().Lookup("namespace")); err != nil {
		panic(err)
	}
	proxyCmd.Flags().String("port", "", "port to forward")
	if err := viper.BindPFlag("POD_PORT", proxyCmd.Flags().Lookup("port")); err != nil {
		panic(err)
	}
	rootCmd.AddCommand(proxyCmd)
}
