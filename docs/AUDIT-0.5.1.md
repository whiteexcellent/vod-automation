# Bağımsız hata denetimi — VOD Automation Studio 0.5.1

Tarih: 6 Aralık 2026, Europe/Istanbul.

## Kapsam ve yöntem

Başlangıç sürümü Windows reposundaki temiz `2c22682a7e6ce84b78b65df9c8ea37224e317b8b` kaydıdır. Denetim kopyasındaki 65 kaynak dosyası bu kayıtla eşleşen manifest üzerinden doğrulandı. Üç bağımsız incelemeci yayınlama/durum takibi, kaynak/kuyruk sürekliliği ve panel/API akışlarını ayrı ayrı ele aldı. Ana inceleme medya dosyası yazma davranışını ve düzeltmelerin birleşimini kontrol etti.

İncelemecilerden varsayımsal uyarı listesi yerine tekrar üretilebilen hata, etki ve küçük düzeltme istendi. Kanıtlar geçici SQLite, sahte HTTP/sağlayıcı yanıtları, gerçek panel işlevleri ve küçük yerel görsellerle üretildi. Gerçek Kick sorgusu, VOD indirme, Google yetkilendirmesi, YouTube yüklemesi, model veya paket indirme yapılmadı. Gerçek kuyruk devam ettirilmedi.

**Sonuç: 7 doğrulanmış hata.** P1 önceliği kalıcı iş sonucunun kaybı/yanlış tamamlanması içindir; P2 önceliği kullanıcı seçimi, kurtarma veya dosya korumasındaki somut kusurlar içindir. Bu sınıflandırma bütün uygulama için güvenlik sertifikası değildir.

## Bulgular

| Kimlik | Öncelik | Eski davranış ve etkisi | Uygulanan düzeltme |
| --- | --- | --- | --- |
| A1 | P1 | Eski YouTube durum sorgusu sürerken aynı işe yeni Shorts yüklenip iş tekrar `uploaded` durumuna dönebiliyordu. Eski sorgu yeni iki-videolu sonucu tek videoyla değiştirip işi tamamlanmış gösterebiliyordu. Shorts sonucu ve sonraki görünürlük/işlenme kontrolleri kayboluyordu. | Durum sorgusu başlangıcındaki ham `state/result/review` birlikte alınıyor. Başarı, geçici hata ve engellenme yazmaları aynı SQL güncellemesinde bu üç değeri karşılaştırıyor; değişmiş işe eski sonuç yazılmıyor. |
| A2 | P2 | İndiricinin sarmaladığı `WaitingForSpace` ve `Retry`, genel kalıcı hataya çevriliyordu. Disk beklemesi `blocked` oluyor, deneme hakkı tüketiliyor; geçici süre aşımı otomatik yeniden denenmiyordu. | Tutulan hata nedenleri geziliyor; duraklatma, disk bekleme, kaynak bekleme ve geçici yeniden deneme türleri öncelikleriyle korunuyor. |
| A3 | P2 | Engellenmiş/başarısız işte başlık veya kapak taslağı kaydedilmemişken yeniden deneme açılabiliyordu. Eski tercihle yükleme sıraya alınıyor ve pencere yenilenince taslak kayboluyordu. | Kaydedilmemiş inceleme varken yeniden deneme hem düğmede hem eylem işleyicisinde durduruluyor. Önce açıkça kaydetmek gerekiyor; başarısız kayıt yeniden denemeye dönüşmüyor. |
| A4 | P2 | Kanal formu sunucunun sürüm denetimini göndermiyordu. Eski bir sekmenin kaydı, diğer sekmede kapatılmış takibi tekrar açabiliyordu. | Form taslağının başlangıç sürümü tutuluyor ve `expected_revision` gönderiliyor. Çakışmada taslak korunuyor; kaydedilmiş ayarlara açıkça dönme eylemi var. |
| A5 | P2 | Bozuk duraklatma kaydında sunucu güvenli biçimde kapalı kalırken panel, sıfır sürüm numaralı hata durumunu eski sayıp önceki “işlemler açık” görünümünü koruyabiliyordu. Panelden güvenli onarım da yapılamıyordu. | Yapılandırma hatası açıkça gösteriliyor ve eski yanıtlar eleniyor. Onarım yalnızca duraklatılmış durum yazar; yeniden çalıştırma ayrı mevcut devam eylemidir. CLI `pause` da güvenli onarım yapar; `resume` bozuk durumu onarıp aynı anda açmaz. |
| A6 | P2 | Doğrudan inceleme API'si NUL içeren başlığı kabul edip saklıyordu; aynı başlık daha sonra yayınlama çözümlemesinde işi engelliyordu. | Başlık kontrol karakteri ve UTF-8 geçerliliği veritabanına yazmadan denetleniyor; geçersiz istek önceki seçimi değiştirmiyor. |
| A7 | P2 | Otomatik kapak yazıcısı hedef veya öngörülebilir geçici dosyadaki sembolik bağlantıyı izleyip başka yerel dosyanın üzerine yazabiliyordu. | Hedef doğrulanıyor, yeni ve özel bir geçici dosya tanıtıcısına yazılıyor, dosya tamamlandıktan sonra atomik değiştiriliyor. Eski geçici bağlantı açılmıyor; kodlama hatasında mevcut kapak korunuyor. |

### A1: Eski durum yanıtının yeni sonucu ezmesi

Kanıt gerçek SQLite ve gerçek yükleyici sınıfını sahte HTTP taşıyıcısıyla kullanır. Sıra `uploaded → queued → running → uploaded` olarak tamamlanır; ardından ilk sorgu geri döner. Eski sürümde eklenen Shorts kimliği iş sonucundan silindi. Önceki test yalnızca `queued` aşamasında durmuştu; aynı duruma geri dönüşü kapsamıyordu.

Yeni karşılaştırma saat damgasına dayanmaz ve şema değişikliği gerektirmez. JSON'un ham saklanan hali kullanıldığı için eski/farklı biçimlenmiş JSON kayıtları da desteklenir. Karşılaştırma başarısız olduğunda yeni sonucu, planlanan zamanı veya günlüğü değiştirmez. İç kontrol alanı public `get/list` yanıtlarına eklenmez.

### A2: İndirme sırasında disk ve süre beklemeleri

İki kanıtta ilk disk kontrolleri başarılıdır; indirme ilerleme kancasında disk bekleme veya süre sınırı oluşur ve neden indiricinin desteklenen `exc_info` sarmalamasında tutulur. Eski sürümde iki iş de `blocked` kaldı. Yeni sürüm disk olayını `waiting_space` ve tüketilmemiş deneme hakkıyla, süre olayını `retry` olarak korur. Kısmi dosya silinmez.

### A3–A6: Panel ve API tutarlılığı

Panel kanıtları gerçek JavaScript işlevlerini kontrollü DOM/fetch yanıtlarıyla çalıştırır; API kanıtları yerel HTTP sunucusu ve geçici veritabanı kullanır. Kaydedilmemiş taslak, iki sekme sürüm çakışması, bozuk runtime kaydı, eski yanıt ve geçersiz başlık ayrı senaryolardır.

A5'te sunucu daha önce de duraklatılmıştı; kusur, panelin yanlış durum göstermesi ve kontrollü onarım yolu eksikliğiydi. Düzeltme gerçek bir ağ açılmasını durdurmuş gibi raporlanmaz. Bozuk kaydın onarımı ile işlemlerin açılması ayrı kararlar olarak tutulur.

### A7: Yerel dosya koruması

Koşul, iş klasöründe önceden bir yerel dosya bağlantısı bulunmasıdır. Bu denetim, uzaktan bir API kullanıcısının bağlantı oluşturabildiğini göstermedi. Küçük geçici dosyalarla iki eski sürüm başarısızlığı gözlendi: hedef bağlantı reddedilmedi; geçici bağlantının hedefindeki korunan baytlar JPEG içeriğiyle değişti.

Yeni regresyonlar hedefi ve eski geçici bağlantıyı korumayı, normal JPEG çıktısı üretmeyi ve kodlama hatasında önceki kapağı koruyup yarım geçici dosyayı temizlemeyi doğrular. Sembolik bağlantı oluşturulamayan Windows hesaplarında bu iki koşullu kontrol atlama olarak ayrıca raporlanır.

## Kanıt dosyaları ve karşı inceleme

- `tests/test_audit_publishing.py`: üç eski durum yanıtı sonucu, ham JSON ve iç alanın public yanıtta bulunmaması.
- `tests/test_audit_intake.py`: gerçek worker/SQLite üzerinden sarmalanmış disk/süre hataları ve kontrol önceliği.
- `tests/test_audit_media.py`: kapak bağlantıları ve başarısız kodlamada dosya koruması.
- `tests/test_audit_api.py` ve panel regresyonları: kısmi inceleme, sürüm çakışması, runtime onarımı ve taslak davranışı.

Yayınlama karşılaştırması ile kapak dosyası düzeltmesi, farklı bir incelemeci tarafından tekrar okundu; bu değişikliklerde ek bir somut engelleyici kusur bulunmadı. Panel/runtime düzeltmelerinin karşı incelemesi, yeni kaydedilene dön işlemi beklerken oturum kapatılırsa kanal düğmelerinin kilitli kalabileceğini saptadı. Bu, başlangıç sürümündeki yedi hatadan ayrı bir geliştirme regresyonuydu ve teslimden önce düzeltildi: oturum geçersizleşince kanalın busy durumu temizlenir, eski oturumdaki reset/kayıt/tarama yanıtı yeni işlemi açamaz. Gerçek çıkış ve yeniden bağlantı işlevleriyle üç gecikmeli yanıt senaryosu ana panel mantık kontrolüne eklendi.

Birleşik kontrol sonuçları ve son sürüm kaydı `QA.md` / `QA_REPORT.json` içinde tutulur. Eski 0.5.0 raporu `QA-0.5.0.md` ve `QA_REPORT-0.5.0.json` olarak korunur.

## Hata sayılmayan veya bu denetimle kapanmayan konular

1. Başlamış arşiv taraması ayar kopyasıyla çalışır. Kanalı değiştirmek veya takibi kapatmak sonraki periyodik taramayı etkiler; başlamış çağrının anında iptali vaat edilmez. Genel duraklatma kontrol noktalarında uygulanır.
2. Sağlayıcının listesi bütün geçmişi garanti etmez. Katalog bunu `history_complete=false` olarak bildirir; silinmiş/özel/süresi dolmuş kaynaklar geri getirilemez.
3. Sonucu belirsiz veya süresi dolmuş YouTube yüklemesinde ikinci video açmak yerine uzlaştırma istemek mevcut bilinçli davranıştır.
4. Google hesabı, hedef kanal kimliği, izleyici kitlesi ve gerçek başlık/kapak seçimi henüz canlı kullanım için tamamlanmış değildir.
5. Windows açılışında başlayan servis, otomatik medya temizleme ve sınırlı baytlı kısa gerçek örnek modu henüz yoktur. Bunlar bu turda gerçekleşmiş hata düzeltmesi olarak sayılmaz.
6. Gerçek Kick/YouTube aktarımı, uzun süreli ağ kopması, platform görüntü kalitesi ve RP konuşma/klip seçimi hâlâ gerçek içerikle doğrulanmalıdır. Bu çevrimdışı denetim bunları kanıtlamaz.

Gerçek işler duraklatılmış kalır; pazartesi veya başka bir tarihte otomatik devam planı oluşturulmaz.
