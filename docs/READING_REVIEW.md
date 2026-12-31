# Review the new FinnEst readings

Read the linked text as it will appear to a learner. Use the actual spelling and judge only the selected passage. Please read before checking any calculated ratings. The links open the plain texts without the estimates.

Choose **Easy** for familiar everyday language, **Medium** for independent reading with occasional lookups, or **Hard** for sustained dictionary use. Use **Easy–Medium** and **Medium–Hard** between those points. Consider vocabulary, syntax, older forms and figurative language. Flag uncertainty or any text errors separately.

Return one line per reading in the release chat or on [the readings pull request](https://github.com/sagarinbabel/finnestdb/pull/350). Partial batches are welcome. No code change is needed. Sagar can review all 33 pending texts. Michael’s Estonian request remains open. Record each reviewer’s own judgment and reconcile conflicting ratings explicitly.

`title | rating | one reason with a short example | reviewer initials | review date (YYYY-MM-DD)`

## Estonian

Michael Nock has been asked to review the 15 additions below and the [three originals](https://github.com/sagarinbabel/finnestdb/issues/343), [Tallinna vanalinn](../internal/catalog/data/et-tallinn-vanalinn-article.txt), [Ta lendab mesipuu poole](../internal/catalog/data/et-mesipuu-poem.txt) and [Linnu keel](../internal/catalog/data/et-linnu-keel-story.txt). Check the naturalness of the two paragraphs in *Herakles*. The source page carries an older editorial notice. The Kunder texts keep their original spelling.

### Article excerpts

- [Herakles](../internal/catalog/data/et-herakles-article.txt)
- [Jaanipäev](../internal/catalog/data/et-jaanipaev-article.txt)
- [Kodu](../internal/catalog/data/et-kodu-article.txt)
- [Pühapäev](../internal/catalog/data/et-puhapaev-article.txt)
- [Varjutus](../internal/catalog/data/et-varjutus-article.txt)

### Stories

- [Hundi äpardus](../internal/catalog/data/et-hundi-apardus-story.txt) (opening excerpt)
- [Kiisk ja säga](../internal/catalog/data/et-kiisk-ja-saga-story.txt)
- [Kuldmuna](../internal/catalog/data/et-kuldmuna-story.txt) (opening excerpt)
- [Waese mehe õnn](../internal/catalog/data/et-waese-mehe-onn-story.txt)
- [Wirmalised](../internal/catalog/data/et-wirmalised-story.txt)

### Poems

- [Hommik](../internal/catalog/data/et-hommik-poem.txt)
- [Külm](../internal/catalog/data/et-kulm-poem.txt)
- [Merehädaline](../internal/catalog/data/et-merehadaline-poem.txt)
- [Tuisk](../internal/catalog/data/et-tuisk-poem.txt)
- [Üks suu](../internal/catalog/data/et-uks-suu-poem.txt)

## Finnish

Sagar reviews the 15 additions below. Please consider how the length of *Hääpäivänä* affects independent reading. The three original Finnish ratings are already recorded.

### Article excerpts

- [Elämän tarkoitus](../internal/catalog/data/fi-elaman-tarkoitus-article.txt)
- [Kapteeni käskee](../internal/catalog/data/fi-kapteeni-kaskee-article.txt)
- [Kuulantyöntö](../internal/catalog/data/fi-kuulantyonto-article.txt)
- [Lumi](../internal/catalog/data/fi-lumi-article.txt)
- [Mämmi](../internal/catalog/data/fi-mammi-article.txt)

### Stories

- [Hirvi](../internal/catalog/data/fi-hirvi-story.txt)
- [Hääpäivänä](../internal/catalog/data/fi-haapaivana-story.txt)
- [Idän halla](../internal/catalog/data/fi-idan-halla-story.txt)
- [Jalopeuran pakeneminen](../internal/catalog/data/fi-jalopeuran-pakeneminen-story.txt)
- [Karhu tuomarina](../internal/catalog/data/fi-karhu-tuomarina-story.txt)

### Poems

- [Hän kulkevi kuin yli kukkien](../internal/catalog/data/fi-han-kulkevi-kuin-yli-kukkien-poem.txt)
- [Laulu onnesta](../internal/catalog/data/fi-laulu-onnesta-poem.txt)
- [Miesten kuoro](../internal/catalog/data/fi-miesten-kuoro-poem.txt)
- [Rauha](../internal/catalog/data/fi-rauha-poem.txt)
- [Syy](../internal/catalog/data/fi-syy-poem.txt)

## After review

The release owner checks the reply against the exact fixture, resolves text errors separately and records only confirmed ratings with the reviewer, date and reason in [reviews.json](../internal/catalog/reviews.json). Run `make gen-catalog` and `make gen-catalog-check`. Verify the displayed level, retained computed level and language coverage before launch. Recheck any changed passage with its reviewer.
