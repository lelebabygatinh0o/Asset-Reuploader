# Asset Reuploader

Copia animações, áudios, imagens e meshes que o cookie da conta dona consegue baixar para outra conta ou grupo.

## Instalação
1. Instale o Go (https://go.dev/dl).
2. Crie uma pasta com `main.go`. Copie `config.exemplo.json` para `config.json` e preencha.
3. Crie a API key em https://create.roblox.com/dashboard/credentials com **Assets: read e write**. Para grupo, a chave precisa de acesso ao grupo.
4. Na pasta: `go run main.go`
5. No Studio, crie um Script, cole `Reuploader.server.luau`, troque o `TOKEN`, clique com o botão direito e escolha **Save as Local Plugin**.
6. Abra uma **cópia** do jogo e clique em **Reupload**. Autorize o acesso a localhost.

## Segurança
- O cookie dá acesso total à conta. Não envie o `config.json` a ninguém nem suba para o GitHub.
- O cookie só é enviado para `develop.roblox.com` e `assetdelivery.roblox.com`.
- Se o cookie vazar, saia de todas as sessões nas configurações do Roblox.

## Limites
- Copia qualquer asset que o cookie da conta dona consiga baixar (próprios, compartilhados com ela, free). Assets de terceiros sem acesso falham no download.
- Arquivos de até 20 MB. Áudio tem cota mensal de envios no Roblox.
- Não trata Decal por ID de decal, SurfaceAppearance, Sky, roupas nem game passes.
- Em scripts, só encontra IDs escritos como `rbxassetid://123`.
- `mapa.json` guarda o que já foi enviado. Apague-o se mudar o destino.