# Grafana 13.2.3 predates security-fixed releases of two externalized data
# source plugins. Replace the plugins this deployment uses with fixed, pinned
# catalog releases and remove vulnerable bundled plugins that are not used.
FROM grafana/grafana:latest@sha256:b28bae15e219c998fb0e0424ed724930cc61b1f61fb404d47c862f9a23f9e572

USER root
RUN rm -rf \
      /usr/share/grafana/data/plugins-bundled/grafana-postgresql-datasource \
      /usr/share/grafana/data/plugins-bundled/prometheus \
      /usr/share/grafana/data/plugins-bundled/influxdb \
      /usr/share/grafana/data/plugins-bundled/jaeger \
      /usr/share/grafana/data/plugins-bundled/stackdriver \
      /usr/share/grafana/data/plugins-bundled/tempo \
 && /usr/share/grafana/bin/grafana cli \
      --pluginsDir /usr/share/grafana/data/plugins-bundled \
      plugins install grafana-postgresql-datasource 13.0.4 \
 && /usr/share/grafana/bin/grafana cli \
      --pluginsDir /usr/share/grafana/data/plugins-bundled \
      plugins install prometheus 13.2.2 \
 && chown -R 472:0 /usr/share/grafana/data/plugins-bundled

USER 472
