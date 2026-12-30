# Validação da M2 do SQL Gateway

**Decisão em 26/12/2026 — M2 aprovada para uso experimental.** O MVP HTTP executa consultas independentes em snapshots locais imutáveis. Um gateway seleciona um worker por requisição e usa mTLS para o transporte privado. A configuração é estática. Consulte o [guia de operação](sql-gateway.md) e o [contrato](sql-gateway-contract.md).

**Conclusão de capacidade** — o gateway distribuiu 9.504 consultas entre os dois workers, incluindo aquecimento. Com os dois slots ocupados no teste de carga mista, a consulta curta foi recusada. Para garantir capacidade interativa, a próxima entrega precisa controlar a admissão antes que o lote ocupe todos os slots. O teste local não demonstrou ganho de vazão sobre o acesso direto.

## Comparação local reproduzível

- Base `880b504e6569` com as mudanças da M1 e da M2. Linux amd64, Intel Core Ultra 7 268V, oito CPUs lógicas, aproximadamente 31 GiB de memória. Go 1.27.5, DuckDB 2.0.1, Arrow Go 18.9.0 e Caddy 2.11.7. Cliente, proxy e servidores na mesma máquina. Uma thread DuckDB e oito slots por processo de execução.
- Executar duas vezes a [comparação do gateway](../deploy/scale/README.md#compare-the-native-gateway). Cada rodada usa o mesmo snapshot local de 100 mil linhas nos três modos. O acesso direto usa um processo. Caddy usa dois processos `serve` com `least_conn`. O gateway usa dois workers. Os cenários com Caddy e gateway têm o mesmo número de processos de execução e o mesmo limite de concorrência. O gateway inclui mTLS, validações privadas e auditoria nos dois lados.
- Por modo, seis repetições com oito requisições simultâneas. Cada repetição mede 1.000 agregações, 400 buscas e 40 respostas grandes em perfis sequenciais. Os percentis e a vazão da tabela são medianas das seis medições. A distribuição inclui o aquecimento de 10%.
- As 25.920 requisições medidas e 2.592 de aquecimento passaram na [validação do cliente](../tools/scale/README.md#reading-the-report). As consultas escalares retornaram 4.950.000 e 7. O cliente validou estrutura, contagem e conclusão da resposta grande sem comparar cada célula. Nenhum ID de execução duplicado. Cada despacho do gateway correspondeu a uma execução no worker esperado com a mesma revisão e o mesmo hash de SQL. A auditoria não registrou texto SQL.

| Perfil | Modo | Consultas/s | p50 (ms) | p95 (ms) | p99 (ms) | Requisições por processo |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| Agregação | Direto | 1.213,1 | 6,17 | 11,95 | 16,07 | 6.600 |
| Agregação | Caddy | 903,9 | 8,12 | 13,54 | 21,32 | 3.341 e 3.259 |
| Agregação | Gateway | 902,0 | 8,17 | 13,93 | 19,80 | 3.285 e 3.315 |
| Busca por ID | Direto | 1.185,1 | 6,03 | 11,68 | 14,94 | 2.640 |
| Busca por ID | Caddy | 913,4 | 8,11 | 13,61 | 16,91 | 1.351 e 1.289 |
| Busca por ID | Gateway | 888,7 | 8,16 | 15,09 | 19,85 | 1.312 e 1.328 |
| 10 mil linhas | Direto | 470,7 | 15,51 | 22,47 | 24,10 | 264 |
| 10 mil linhas | Caddy | 338,1 | 21,85 | 28,25 | 31,04 | 132 e 132 |
| 10 mil linhas | Gateway | 263,6 | 26,00 | 44,01 | 47,10 | 128 e 136 |

### Variações acima do limiar de 10% da M1

Na busca por ID, o p95 do gateway foi 10,9% maior que o do Caddy. Para respostas grandes, a vazão caiu 22,0% e o p95 aumentou 55,8%. A diferença se concentrou na primeira rodada. Nela, as medianas de vazão para respostas grandes foram 202,9/s no gateway e 334,5/s no Caddy. Na repetição da matriz, foram 340,0/s e 346,3/s.

O tempo mediano registrado pelo próprio worker para respostas grandes, com aquecimento, variou entre 17,91 e 11,24 ms no gateway e entre 12,27 e 11,65 ms no Caddy. A duração no worker inclui a entrega da resposta e pode refletir contrapressão. Os tempos já variam dentro do worker, e o ensaio não separa o custo de TLS, serialização, cópia, rede e disputa por CPU. A M3 deve medir tempo até o primeiro e o último byte, memória e CPU por processo e repetir com a ordem dos modos alternada. Usar hosts independentes antes de dimensionar produção.

## Admissão e recuperação

### Interferência de consultas que consomem CPU

Um ensaio complementar usou o snapshot de 100 mil linhas, uma thread e **um slot por worker**. O cliente Python aqueceu o pool com dez consultas curtas. Cada rodada programou 20 buscas em intervalos de 50 ms, com prazo de referência de 100 ms desde a chegada programada. A medição começou 180 ms após o envio de zero, uma ou duas agregações. O cliente comparou o valor de cada resultado com o esperado e confirmou que todos os lotes terminaram após a última resposta curta. As três rodadas por cenário ocorreram no mesmo host da regressão Go em andamento. Interpretar os tempos como observações de admissão sob carga, sem extrapolar para um objetivo de serviço.

```sql
SELECT amount AS n FROM scale.main.samples WHERE id = 7;

SELECT CAST(sum((a.id * b.id) % 97) AS BIGINT) AS n
FROM scale.main.samples a CROSS JOIN scale.main.samples b
WHERE b.id < 6000;
```

| Slots ocupados pelo lote | Curtas em até 100 ms | HTTP 503 | Mediana dos p95 de sucesso | Agregações concluídas |
| ---: | ---: | ---: | ---: | ---: |
| 0 de 2 | 60/60 | 0 | 7,07 ms | 0 |
| 1 de 2 | 60/60 | 0 | 7,02 ms | 3 |
| 2 de 2 | 0/60 | 60 | Sem sucesso | 6 |

As nove agregações levaram entre 1,42 e 1,69 s. O resultado mostra a diferença entre ter um worker livre e ter capacidade reservada. A M2 encaminhou as buscas enquanto havia um slot disponível. O próximo ensaio deve manter o mesmo orçamento, reservar um slot interativo e observar quanto o segundo lote espera antes de executar. Registrar todas as recusas e o progresso dos dois lotes.

### Leitores lentos e substituição de workers

O [teste integrado](../cmd/curral/cluster_e2e_test.go) com `CURRAL_CLUSTER_MIXED_LOAD=1` usa um slot por worker. Um leitor parou após a primeira linha de uma resposta de aproximadamente 32 MiB. Uma consulta curta passou pelo outro worker. Com dois leitores parados, o gateway respondeu 503 com `Retry-After: 1`. Depois de desconectar o primeiro leitor, novas sondagens confirmaram que o slot voltou a aceitar consultas enquanto o segundo continuava ocupado. A auditoria associou as leituras canceladas ao status 499. O teste verifica a recuperação sem repetir a consulta despachada.

Em outro ensaio local, dois workers receberam duas consultas cada. O primeiro foi substituído por outro com o mesmo endereço e ID e capacidade alterada de dois para três slots. Após a sondagem, as oito novas consultas foram executadas pelo segundo worker original. Ao retirar esse worker, o gateway retornou 200 em `/healthz`, 503 em `/readyz` e 503 na consulta. O processo substituto não executou consultas. A troca exige drenagem e registro coordenado.

## Qualidade e segurança

- Após as correções, a suíte completa passou nos 17 pacotes com testes. O orquestrador executou a suíte no Linux com Python e carga mista habilitados.

  ```sh
  CURRAL_CLUSTER_MIXED_LOAD=1 CURRAL_CLUSTER_PYTHON=1 go test -race -count=1 -tags duckdb_arrow ./...
  ```

- O manifesto de código, testes e fixtures teve SHA-256 `62a17f7ceb37a5b73e605bcc4a55f89ddad265e3a240ae1f8a47501641bde1ab`. Ele inclui os 38 arquivos Go, Python, YAML, Rego e `go.mod` alterados ou novos em relação à base, em ordem de caminho, com uma linha de `sha256sum` por arquivo.
- A primeira execução com detector de corridas revelou duas falhas. No Arrow, um inteiro nulo foi decodificado corretamente, mas continha um byte físico não nulo. A saída IPC e Flight passou a limpar os slots de largura fixa, inclusive booleanos, filhos ocultos e bytes de linhas cortadas. O teste verifica também o inteiro exato 9.007.199.254.740.993, esquema, trailers e fim do fluxo. A correção não cobre conteúdo de tamanho variável nem entradas inutilizadas de dicionários. Layouts aninhados sem suporte são recusados.
- Um cancelamento no Flight standalone retornou `InvalidArgument`. Agora, quando o contexto já terminou e o DuckDB devolve uma interrupção nativa, a execução preserva o cancelamento ou prazo. Foram verificados também erros normais com contexto cancelado e interrupções sem cancelamento.
- Compilação da CLI padrão, com Arrow e com Arrow e agente. `go vet` nas quatro combinações de tags. `go mod verify` aprovado e `govulncheck -tags duckdb_arrow ./...` sem achados no código Go examinado. A verificação de dependências Go não cobre integralmente as bibliotecas nativas.
- Regressão sem Arrow dos pacotes alterados, regressão do agente com detector de corridas, integração do cliente Python e três fuzzers do engine por cinco minutos cada. `FuzzWriteTargets`, `FuzzWriteTargetsGrammar` e `FuzzProtectDifferential` concluíram sem falhas.
- Cenários de autenticação, mTLS, delegação, revisão divergente, RLS, máscaras, escritas recusadas inclusive para administrador, cancelamento, saturação, fila de auditoria cheia, perda do marcador final, trailers e quarentena. A M2 continua limitada a um gateway, sem cotas globais, isolamento físico, catálogo remoto, recarga dinâmica ou Flight no cluster. Docker, R2 e escala em múltiplos hosts ficaram fora desta validação.

As próximas etapas estão no [roteiro pós-MVP](sql-gateway-roadmap.md).
