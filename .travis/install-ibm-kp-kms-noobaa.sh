#!/bin/sh
set -o errexit

echo "💬 Set the kms token secret"
if [ -z "$IBM_KP_SERVICE_API_KEY" ]; then
    echo "Please define IBM KP API key"
    exit 0
fi

secret=kms-token-secret
kubectl create secret generic $secret \
  --from-literal=IBM_KP_SERVICE_API_KEY=$IBM_KP_SERVICE_API_KEY
echo TOKEN_SECRET_NAME=$secret >> $GITHUB_ENV

echo "💬 Install NooBaa CRD"
./build/_output/bin/noobaa-operator-local crd create

echo "💬 Install CNPG for the KMS test systems"
./build/_output/bin/noobaa-operator-local install cnpg install -n default
kubectl -n default rollout status deployment/cnpg-controller-manager --timeout=180s

echo "💬 Create NooBaa operator deployment"
./build/_output/bin/noobaa-operator-local operator --operator-image=$OPERATOR_IMAGE install
