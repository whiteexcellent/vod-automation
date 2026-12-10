# V1 kabul kaydı

Her madde ilgili uçtan uca deneme ve tarihli kanıtla kapatılır. Yerel deneyler [test matrisinde](TEST-MATRIX.md) izlenir.

## Çekirdek ve güvenilirlik

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A01 | Kalıcı görev motoru ve çökme kurtarma | Süreç kesintisi ve yeniden başlatmada kalıcı görev ve doğrulanmış sonuç. | Açık |
| A02 | Çifte işlem ve duplicate upload koruması | Yinelenen olaylar ve kayıp son yanıtta tek dış işlem. | Açık |
| A03 | SQLite migration ve veri bütünlüğü | Desteklenen eski şemalardan yükseltme ve integrity_check. | Açık |
| A04 | Disk yönetimi ve güvenli temizlik | Dolu disk, aktif proje ve temizlik sırasında kesinti. | Açık |
| A05 | Ölçülmüş CPU/RAM performansı | Boşta ve uzun VOD yükünde süreç bazında CPU/RAM ölçümü. | Açık |

## Kick ve otomasyon

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A06 | Gerçek Kick bağlantısı ve yayın takibi | Yetkili kanal üzerinde gerçek başlangıç ve bitiş kaydı. | Açık |
| A07 | İzinli otomatik VOD keşfi ve indirme | İzinli kaynaktan bulunan VOD’un yayın kimliği ve indirilmiş dosyası. | Açık |
| A08 | Chat toplama ve coverage yönetimi | Gerçek teslimat ve boşluklarla saat aralığı sorgusu. | Açık |
| A09 | Kanal bazlı otomasyon profilleri | İki kanalın kalıcı ve birbirinden bağımsız ayarları. | Açık |
| A10 | Uçtan uca otomatik iş akışı | Yayın bitişinden gizli yüklemeye gerçek kimliklerle izlenebilir zincir. | Açık |

## Medya ve editörler

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A11 | Kalite ve FPS koruma | CFR/VFR, ses ve çıktı zamanlaması ile uzun VOD karşılaştırması. | Açık |
| A12 | Çok katmanlı video editörü | Örtüşen video ve diğer katmanlarla yeniden açılan proje ve çıktı. | Açık |
| A13 | Ses, geçiş ve keyframe sistemi | Önizleme ile dışa aktarımda ses, keyframe ve geçiş zamanlaması. | Açık |
| A14 | Proxy ve tahribatsız proje yönetimi | Proxy ile düzenleme ve kaynaktan dışa aktarmada orijinal SHA-256. | Açık |
| A15 | Gelişmiş chat ve senkronizasyon | Chat kayması, boşluklar, rozet/emote ve uzun VOD renderı. | Açık |
| A16 | Gelişmiş kapak ve şablon sistemi | Kaydedilip yeniden açılan şablondan hedefe uygun doğrulanmış kapak. | Açık |

## YouTube

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A17 | Gerçek OAuth ve hedef kanal doğrulaması | Yetkili OAuth ve beklenen gerçek kanal kimliği. | Açık |
| A18 | Private resumable upload | Kopma sonrası aynı oturumdan tamamlanan, gizliliği doğrulanan video. | Açık |
| A19 | Bağımsız thumbnail retry | Kapak hatasından sonra video yüklemesi tekrarlanmadan başarı. | Açık |
| A20 | Video ve playlist yönetimi | Yetkili kanalda geri okunan metadata ve playlist üyeliği. | Açık |

## Kurulum ve dağıtım

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A21 | Temiz Windows EXE kurulumu | Temiz Windows makinede standart kullanıcıyla kurulum. | Açık |
| A22 | Tray ve autostart yaşam döngüsü | Oturum açma, arayüz kapatma, tam çıkış ve yeniden başlatma. | Açık |
| A23 | Gerçek Linux sunucu testi | Native Linux ve systemd ile başlatma, durdurma ve kurtarma. | Açık |
| A24 | Hibrit ve makineler arası aktarım | İki ayrı makine, kesilen aktarım, doğru SHA-256 ve kayıt. | Açık |
| A25 | Yedekleme ve felaket kurtarma | Yeni dizine restore, medya doğrulaması ve duraklatılmış otomasyon. | Açık |
| A26 | Güvenli güncelleme ve rollback | İmzalı sürüme yükseltme ve hata sonrası veri kaybetmeden geri dönüş. | Açık |

## Nihai ürün kalitesi

| ID | Şart | Gerekli kanıt | Kabul |
| --- | --- | --- | --- |
| A27 | Türkçe ve İngilizce işlevsel UI | İki dilde gerçek kullanıcı akışları ve klavye erişimi. | Açık |
| A28 | Başka IDE için tasarım devir paketi | API, bileşenler, tema ve örnek verilerle bağımsız tasarım devri. | Açık |
| A29 | Kullanıcı ve geliştirici dokümantasyonu | TR/EN rehberlerle temiz kurulumdan ilk sonuca kullanıcı denemesi. | Açık |
| A30 | Bağımsız güvenlik denetimi | Bağımsız inceleme, kapatılan bulgular ve kapsam raporu. | Açık |
| A31 | Uzun süreli kararlılık ve E2E testleri | Uzun süreli çalıştırma ve A–G senaryolarının ayrı kanıtları. | Açık |
| A32 | İmzalı release paketi ve yayın onayı | İmza, SBOM, lisans, hash ve yayın izniyle aynı commit’ten paket. | Açık |
