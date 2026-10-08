from shiny import App, reactive, render, ui

app_ui = ui.page_fillable(
    ui.h2("Hello from Python Shiny"),
    ui.input_slider("n", "Number", min=1, max=100, value=20),
    ui.output_text_verbatim("result"),
    ui.output_text("who"),
)


def server(input, output, session):
    @reactive.calc
    def squares():
        return [i * i for i in range(1, input.n() + 1)]

    @render.text
    def result():
        return f"Sum of the first {input.n()} squares: {sum(squares())}"

    @render.text
    def who():
        user = session.http_conn.headers.get("x-platform-user")
        return f"Signed in as {user}" if user else ""


app = App(app_ui, server)
