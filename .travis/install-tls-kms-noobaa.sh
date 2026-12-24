#!/bin/sh
set -o errexit

echo "💬 Install NooBaa CRD"
./build/_output/bin/noobaa-operator-local crd create

echo "💬 Install CNPG for the KMS test systems"
./build/_output/bin/noobaa-operator-local install cnpg install -n default
kubectl -n default rollout status deployment/cnpg-controller-manager --timeout=180s

echo "💬 Create NooBaa operator deployment"
./build/_output/bin/noobaa-operator-local operator --operator-image=$OPERATOR_IMAGE install
sleep 5
kubectl wait pod -l noobaa-operator  --for condition=ready --timeout=60s

echo "💬 Deploy TLS Vault"
./.travis/deploy-validate-vault.sh # borrowed from rook

# Vault api address
api_address=$(kubectl logs vault-0| grep "Api Address"  | awk '{print $3}')
echo API_ADDRESS=$api_address >> $GITHUB_ENV