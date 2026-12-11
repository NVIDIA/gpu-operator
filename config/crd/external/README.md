# DRA driver CRDs

These files are copied without modification from
[`kubernetes-sigs/dra-driver-nvidia-gpu` at commit
`b1d428c3c74834043a4aee2d2b24f87feefa4bef`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/tree/b1d428c3c74834043a4aee2d2b24f87feefa4bef/deployments/helm/dra-driver-nvidia-gpu/crds)
(upstream main during v0.6.0 development). They are upstream-generated assets; do not edit
them locally. To update, copy all three CRDs from the desired upstream revision,
update this reference, and run `make sync-crds`.

`make sync-crds` copies these files into the Helm chart and OLM bundle alongside
the operator-generated CRDs. `make validate-generated-assets` checks the copies.

Update the chart and OLM bundle image pins together with the CRDs. Use the DRA
image built from the same upstream revision so the schemas match the driver.

The OLM build includes this directory via `config/manifests`. The shared
Kustomize manifests used by `make uninstall` and `make undeploy` omit it.
