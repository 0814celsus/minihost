# Base image for Python projects: Python + uv + Quarto + Shiny/Jupyter for rendering.
FROM python:3.13-slim-bookworm

ARG QUARTO_VERSION=1.10.18
ARG UV_VERSION=0.12.23

RUN apt-get update \
 && apt-get install -y --no-install-recommends curl ca-certificates git \
 && rm -rf /var/lib/apt/lists/*

RUN curl -fsSL "https://github.com/astral-sh/uv/releases/download/${UV_VERSION}/uv-x86_64-unknown-linux-gnu.tar.gz" \
      | tar -xz --strip-components=1 -C /usr/local/bin \
 && curl -fsSL "https://github.com/quarto-dev/quarto-cli/releases/download/v${QUARTO_VERSION}/quarto-${QUARTO_VERSION}-linux-amd64.tar.gz" \
      | tar -xz -C /opt \
 && ln -s "/opt/quarto-${QUARTO_VERSION}/bin/quarto" /usr/local/bin/quarto

ENV VIRTUAL_ENV=/opt/venv \
    PATH=/opt/venv/bin:$PATH \
    UV_PROJECT_ENVIRONMENT=/opt/venv \
    UV_COMPILE_BYTECODE=1 \
    UV_LINK_MODE=copy \
    UV_PYTHON_DOWNLOADS=never \
    QUARTO_PYTHON=/opt/venv/bin/python

RUN uv venv /opt/venv \
 && uv pip install --python /opt/venv/bin/python shiny jupyter-core nbformat nbclient ipykernel pyyaml marimo

RUN useradd --uid 10001 --create-home --shell /bin/bash app \
 && mkdir -p /app /data && chown app:app /app /data
WORKDIR /app
