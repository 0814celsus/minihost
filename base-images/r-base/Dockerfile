# Base image for R projects: R + Quarto + common Shiny/reporting packages.
FROM rocker/r-ver:4.5

ARG QUARTO_VERSION=1.10.18

RUN apt-get update \
 && apt-get install -y --no-install-recommends curl ca-certificates git \
      libcurl4-openssl-dev libssl-dev libxml2-dev zlib1g-dev \
 && rm -rf /var/lib/apt/lists/*

RUN curl -fsSL "https://github.com/quarto-dev/quarto-cli/releases/download/v${QUARTO_VERSION}/quarto-${QUARTO_VERSION}-linux-amd64.tar.gz" \
      | tar -xz -C /opt \
 && ln -s "/opt/quarto-${QUARTO_VERSION}/bin/quarto" /usr/local/bin/quarto

RUN install2.r --error --skipinstalled renv pak shiny bslib rmarkdown knitr jsonlite \
 && R -q -e 'options(pak.no_extra_messages = TRUE); pak::sysreqs_fix_installed()' \
 && rm -rf /var/lib/apt/lists/*

# renv.lock files are restored into the site library (see the project Dockerfile
# template), so a repo's renv/activate.R must not switch to an empty project library.
ENV RENV_ACTIVATE_PROJECT=FALSE \
    RENV_CONFIG_SANDBOX_ENABLED=FALSE \
    RENV_CONFIG_REPOS_OVERRIDE=https://packagemanager.posit.co/cran/__linux__/noble/latest

RUN useradd --uid 10001 --create-home --shell /bin/bash app \
 && mkdir -p /app /data && chown app:app /app /data
WORKDIR /app
