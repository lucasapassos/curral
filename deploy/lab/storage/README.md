# Laboratório local de armazenamento

O exercício executa um servidor MinIO real em Podman rootless, grava dois snapshots Iceberg em S3 e consulta os arquivos Parquet que o PyIceberg resolve para cada snapshot. O catálogo SQL usa SQLite local. O DuckDB materializa o snapshot mais recente em um arquivo autossuficiente para o gateway Curral.

## Executar

Use Linux x86-64 ou ARM64, Bash, utilitários GNU, `flock`, Podman rootless com rede funcional, `uv` e CPython 3.12 já instalado e detectável pelo `uv`. A execução precisa de acesso HTTPS a PyPI, ao registro público `cgr.dev` e a `extensions.duckdb.org`. O lock fixa versões e hashes dos pacotes. O script usa o manifesto OCI do MinIO correspondente à arquitetura e carrega a extensão oficial assinada `httpfs` para a versão fixada do DuckDB.

```bash
out=$(mktemp -d "$HOME/.cache/curral-storage-out.XXXXXXXX")
deploy/lab/storage/run.sh "$out"
cat "$out/result.json"
```

Passe exatamente um diretório existente, absoluto, gravável, privado e pertencente ao usuário. Mantenha-o fora do checkout. O script serializa execuções no mesmo destino com `flock`. Ele cria o ambiente Python, caches, armazenamento do Podman, SQLite e objetos S3 em um diretório temporário em `~/.cache` ou em `~` quando `.cache` está ausente. A porta S3 é dinâmica e escuta em `127.0.0.1`. As credenciais são geradas a cada execução. O contêiner e o diretório temporário são removidos no encerramento normal, inclusive em falhas tratadas.

`LAB_GB` vale `1` por padrão. Os perfis explícitos são `10`, `50`, `100` e `250`. Cada GB corresponde a pelo menos 1.000.000.000 bytes de payload sintético. Os arquivos Parquet são gravados sem compressão, e o relatório inclui seus tamanhos físicos. A geração usa lotes de até 32 MiB de payload. A materialização no DuckDB grava até oito arquivos por transação com `CHECKPOINT` entre os lotes. Execute um perfil grande por vez.

```bash
LAB_GB=10 deploy/lab/storage/run.sh "$out"
```

O pré-voo exige `3 × LAB_GB + 3` GB livres se os diretórios temporário e de saída compartilham o sistema de arquivos. Em sistemas de arquivos distintos, exige `2 × LAB_GB + 2` GB no temporário e `1,5 × LAB_GB` arredondado para cima mais 1 GB na saída. Essa é uma margem de planejamento. Outras cargas e cotas podem afetar o espaço disponível durante a execução. Execuções bem-sucedidas podem preservar vários arquivos publicados no destino.

## Evidências e integração

- O primeiro commit contém a metade inicial das ordens. O segundo acrescenta as demais. O relatório registra IDs, contagens de arquivos e linhas, tamanhos Parquet, consultas agregadas e filtro por inquilino. Os dados usam uma semente fixa e o resultado das consultas inclui uma soma dos hashes do payload.
- O laboratório encerra o MinIO com `SIGKILL`, verifica que o endpoint fica indisponível e observa falhas nas leituras com PyIceberg e DuckDB. Durante a interrupção, abre em modo somente leitura o DuckDB materializado e confere seus resultados. Depois reinicia o mesmo contêiner com o mesmo diretório de dados, reabre o catálogo SQLite e valida os manifestos dos dois snapshots e os resultados remotos do snapshot atual.
- `result.json` tem `status: "ok"` somente após validação, remoção do contêiner e publicação. Um código de saída diferente de zero indica falha. Para um destino válido, o relatório de falha identifica a etapa alcançada.
- A publicação é atômica e usa `sales-<sha256>.duckdb`, permissões `0400`, escritor fechado e ausência de WAL. O relatório informa o caminho, o tamanho e o digest. Use `sha256sum` para verificar a cópia e disponibilize o arquivo em modo somente leitura a todos os processos que usam o catálogo do gateway.

Exemplo de entrada no catálogo, substituindo o caminho pelo campo `publication.path` do relatório.

```yaml
databases:
  - name: sales
    path: /caminho/privado/sales-<sha256>.duckdb
    options: { READ_ONLY: true }
default: sales
```

O arquivo oferece `sales.main.orders` com `order_id`, `tenant_id`, `amount_cents` e `payload`. A validação local usa a versão 2.0.1 do DuckDB, alinhada à dependência Go do gateway. Consulte o [guia do gateway](../../../docs/sql-gateway.md) para implantar esse arquivo.

O cenário cobre dois snapshots incrementais e recuperação de um processo MinIO com disco intacto. As consultas remotas do DuckDB usam `httpfs` para ler os Parquets selecionados pelos manifestos que o PyIceberg planeja. O SQLite e a instalação S3 são temporários. O resultado de desempenho reflete a máquina local.
