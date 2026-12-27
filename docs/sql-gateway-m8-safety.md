# M8 — Segurança da execução distribuída

**Decisão proposta** — Manter o SQL geral em um worker e a [M7](sql-gateway-m7.md)
opcional. O piloto devolve contagens e somas ao gateway. Redistribuir linhas,
chaves ou estados de agregação expõe dados a novos leitores antes da redução.
Condicionar qualquer piloto com essa troca aos critérios abaixo. Escritas
distribuídas ficam fora desta decisão, conforme o [roteiro](sql-gateway-roadmap.md).

## Garantias atuais e onde terminam

- O [servidor](../internal/server/server.go) submete a inspeção e a identidade
  à política, exige limites e proteções e reconcilia a admissão após a inspeção.
  A [reescrita](../internal/engine/rewrite.go) verifica a origem das leituras
  protegidas e recusa dependências que não consegue justificar.
- Na M7, o [worker](../internal/server/cluster_worker.go) reconstrói a consulta.
  [authorizePartition](../internal/server/cluster_jobs.go) exige uma tabela
  resolvida, autoriza também a agregação sem cortes e compara limites, filtros
  e máscaras. O [subconjunto permitido](../internal/engine/partition_protection.go)
  restringe predicados e aceita máscaras de inteiro constante ou nulo tipado.
- O [gateway de trabalhos](../internal/server/cluster_jobs.go) fixa o prazo desde
  a chegada e compara os resumos das decisões ao receber os parciais. Essa
  comparação chega tarde para impedir uma transferência anterior entre workers.
  O resumo cobre limites e proteções. Ele não autentica o conteúdo de um arquivo.
- O [redutor](../internal/partition/run.go) emite cada partição uma vez, confere
  trabalho, revisão e índice, exige todas as contribuições e cancela as demais
  em caso de erro. O [gateway](../internal/server/cluster_gateway.go) vincula
  cota e vaga para preservar ambas quando o cancelamento é incerto.

## Contrato proposto para leituras distribuídas

1. **Antes da troca**, autorizar a consulta original com ator, sujeito delegado
   e papéis. Fixar plano, snapshot, revisão de política e decisão por fonte.
   Cada produtor e consumidor deve confirmar identidade, instância, fontes,
   destino e operação permitidos. O coordenador só libera a transferência
   após verificar todas as confirmações da etapa. Recusar equivalência incerta.
2. Admitir cada tentativa em pool autorizado e reconciliar as cotas após a
   inspeção, inclusive as do ator entre delegações. Preservar reservas interativas.
   Aplicar ao trabalho inteiro o prazo original e os limites de saída. Orçar
   também rede, memória e temporários acumulados, inclusive nas repetições.
3. Aplicar RLS e máscaras na origem com a semântica da consulta local, antes
   de calcular chaves de junção, partição, ordenação, janela ou `DISTINCT`.
   Exportar só os campos necessários. Proteger também hashes, estatísticas e
   arquivos temporários que permitam inferir valores ou presença de linhas.
4. Usar mTLS entre instâncias e cifrar artefatos em repouso. Assinar um
   manifesto com trabalho, etapa, partição, tentativa, produtor, consumidores,
   plano, decisão, snapshot, esquema, blocos ordenados, tamanhos, hashes e
   expiração. Verificar assinatura e escopo antes da leitura e cada bloco
   antes do uso. Exigir o conjunto completo, inclusive partições vazias.
5. Publicar atomicamente uma única tentativa por partição. Só repetir leitura
   determinística com entradas imutáveis, nova admissão e tentativa anterior
   impedida de publicar. Se a confirmação se perder, consultar o registro
   durável. Sem certeza sobre o vencedor, abortar sem entregar resultado.
6. Na desconexão, expiração ou falha definitiva, parar novos despachos,
   cancelar filas, produtores e consumidores e recusar publicações tardias.
   Reconciliar reservas incertas. Revogar acessos e apagar cópias ao término,
   inclusive no sucesso. Definir validade máxima e coleta de órfãos após queda.
7. Estender a [auditoria](../internal/audit/audit.go) para correlacionar ator,
   sujeito, trabalho, etapa, partição, tentativa, instância, revisões, decisão,
   bytes, publicação, cancelamento e limpeza. Omitir dados, SQL, parâmetros,
   credenciais e links de acesso. Registrar um único desfecho por trabalho.

## Cenários negativos de aceite propostos

| Falha induzida | Evidência exigida |
| --- | --- |
| A máscara muda com o SQL do fragmento ou o consumidor usa outra revisão | Recusa antes do primeiro byte de troca. |
| Duas chaves distintas viram nulo pela máscara e uma linha é excluída por RLS | Junção, janela e contagem distinta coincidem com a referência local. Nenhuma chave original ou linha excluída aparece na troca ou no disco intermediário. |
| O ator troca de sujeito com a cota cheia ou tenta usar a reserva interativa | Nenhum despacho adicional nem renovação de prazo. |
| Outro trabalho tenta ler o artefato ou o leitor apresenta autorização expirada | Acesso negado e auditado, sem entrega de dados. |
| Falta um bloco ou uma partição vazia, ou chega um bloco adulterado, repetido ou de outro snapshot | Nenhum sucesso parcial. |
| O produtor cai após publicar e a tentativa antiga reaparece | Uma única contribuição confirmada ou falha integral se o registro estiver indisponível. |
| O cliente desconecta durante a troca e um worker fica isolado | Sem publicação tardia. A auditoria permite conferir cancelamento, reconciliação e remoção dos órfãos dentro da validade definida. |
