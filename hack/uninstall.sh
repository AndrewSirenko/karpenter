#!/usr/bin/env bash
set -uo pipefail
kubectl delete mutatingwebhookconfiguration csi-volume-slots-webhook --ignore-not-found
kubectl delete ns csi-volume-slots --ignore-not-found --wait=true
kubectl delete clusterrolebinding,clusterrole csi-volume-slots-webhook --ignore-not-found
