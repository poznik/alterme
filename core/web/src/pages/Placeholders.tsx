export function Modules() {
  return (
    <>
      <h1>Модули</h1>
      <section className="card">
        <p>Установленных модулей пока нет.</p>
        <p className="mute">
          Здесь будут экземпляры модулей: запуск, остановка, настройки и права. Появится вместе с установкой модулей.
        </p>
      </section>
    </>
  );
}

export function Catalog() {
  return (
    <>
      <h1>Каталог</h1>
      <section className="card">
        <p>Каталог модулей пока не подключён.</p>
        <p className="mute">Здесь будут модули и наборы из официального каталога с экраном прав перед установкой.</p>
      </section>
    </>
  );
}

export function NotFound() {
  return (
    <>
      <h1>Нет такой страницы</h1>
      <p className="mute">Выберите раздел в меню.</p>
    </>
  );
}
