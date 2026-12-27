# Observação local do Curral Lab

Use com os dois gateways do laboratório em execução. O observador requer
Python 3.9+, `kubectl` no `PATH` e Podman local no Linux. Baixe as imagens
antes de executar.

```sh
podman --remote=false pull docker.io/prom/prometheus:v3.5.0
podman --remote=false pull docker.io/grafana/grafana:12.3.1
```

```sh
out=$(mktemp -d)
KUBECONFIG=/caminho/para/kubeconfig \
  LAB_NAMESPACE=curral-lab LAB_CONTEXT=kind-curral-lab \
  deploy/lab/observe/run.sh "$out"
cat "$out/result.json"
```

O diretório de saída deve existir, pertencer ao usuário atual e ter modo
privado, como `0700`. Contexto e namespace têm os valores acima como padrão.
Para um laboratório com nome aleatório, passe o contexto `kind-curral-lab-<sufixo>`,
com oito dígitos hexadecimais minúsculos.
O único acesso ao Kubernetes consiste no `port-forward` para a porta de
métricas (9090) dos pods `curral-0-gateway-0` e `curral-1-gateway-0`.

O Prometheus coleta a cada 5 segundos. O dashboard mostra saúde do scrape,
capacidade, filas, tentativas por status HTTP, latência p95, pressão dos workers
e geração de inventário. Os gráficos de tentativas e latência precisam de
tráfego para mostrar dados. O Prometheus avalia três regras de alerta para
scrape indisponível, capacidade degradada e fila persistente. O estado das regras
fica disponível na página `/alerts` do Prometheus.

O `result.json` registra versões, saúde dos dois alvos, amostras de capacidade e
workers prontos, avaliação das regras, leitura do dashboard provisionado e uma
consulta ao Prometheus via Grafana. Também registra falhas e o resultado da
limpeza. Cada execução substitui o `result.json` do diretório informado.

Passe `--keep-open` para abrir os URLs exibidos e visualizar o laboratório até
`Ctrl+C`. Os três tipos de listener (port-forwards, Prometheus e Grafana) usam
portas dinâmicas no loopback IPv4. O Grafana oferece acesso anônimo de leitura aos
usuários locais. Ao sair, o processo encerra seus port-forwards e remove seus
contêineres e os respectivos dados temporários, preservando o `result.json`.
