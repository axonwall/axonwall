# Alpine builder image pin for build-alpine-iso.sh (Audit D18).
#
# This Dockerfile exists so Dependabot's docker ecosystem tracks and
# updates the builder pin: build-alpine-iso.sh reads the FROM reference
# below and runs it directly (the ISO build tools are apk-added inside
# the container at runtime), so nothing is ever built from this file.
# Keep the tag + digest pin. A builder minor bump also needs
# ALPINE_ISO_VERSION and the base-ISO SHA-256 pins in
# build-alpine-iso.sh updated by hand.
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
