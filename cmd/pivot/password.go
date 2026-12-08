package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"hyperspike.io/pivot/internal/kubernetes"
)

var passwordCmd = &cobra.Command{
	Use:   "password",
	Short: "fetch the generated pivot password",
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.TODO()
		kube, err := kubernetes.NewK8s(ctx, getLogger(cmd),
			viper.GetString("PIVOT_CONTEXT"), cmd.Flag("namespace").Value.String(), false)
		if err != nil {
			panic(err)
		}
		pass, err := kube.GetPivotPassword(cmd.Flag("user").Value.String())
		if err != nil {
			panic(err)
		}
		fmt.Println(pass)
	},
}

func init() {
	passwordCmd.Flags().StringP("user", "u", "pivot", "Gitea user passed to pivot run")
	passwordCmd.Flags().StringP("namespace", "n", kubernetes.DefaultNamespace, "namespace passed to pivot run")
	rootCmd.AddCommand(passwordCmd)
}
