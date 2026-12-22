GO=go
GO111MODULE=on
CMDS=scheduler vGPUmonitor remoteGPUmonitor
DEVICES=nvidia
OUTPUT_DIR=bin
TARGET_PLATFORMS=linux/amd64
GOLANG_IMAGE=golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
NVIDIA_IMAGE=nvidia/cuda:13.5.0-cudnn-devel-ubi8@sha256:25ec0bcb3b5bfaf567a105e07268ef685ef81e0a02c79142f4fea3e32d11a7f3
DEST_DIR=/usr/local/vgpu/

VERSION = v0.0.1
IMG_NAME =hami
IMG_TAG=${VERSION}
