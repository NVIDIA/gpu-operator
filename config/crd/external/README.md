# DRA driver CRDs

These files are copied without modification from
[`kubernetes-sigs/dra-driver-nvidia-gpu` at commit
`5da6f62540fe3f807ba7023cc5b0690451072b3d`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/tree/5da6f62540fe3f807ba7023cc5b0690451072b3d/deployments/helm/dra-driver-nvidia-gpu/crds)
(the v0.6.0 development branch). They are upstream-generated assets; do not edit
them locally. To update, copy all three CRDs from the desired upstream revision,
update this reference, and run `make sync-crds`.

`make sync-crds` copies these files into the Helm chart and OLM bundle alongside
the operator-generated CRDs. `make validate-generated-assets` checks the copies.
